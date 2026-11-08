// Package handoffhub implements the Hub administrator use cases for
// cross-agent handoffs. It composes the handoff state machine with two
// consumer-side ports: persisted records and source-lineage resolution. It
// never opens storage, HTTP or an Agent.
package handoffhub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"agentrepo/internal/handoff"
)

// Options supplies deterministic time and IDs in tests, and the summary CAS the
// Hub stores bodies in. Production leaves Now and NewID nil.
type Options struct {
	Now       func() time.Time
	NewID     func(prefix string) string
	Summaries handoff.SummaryCAS
}

// Service is the Hub-side handoff administrator resource.
type Service struct {
	repo      handoff.AdminRepository
	sources   handoff.SourceResolver
	summaries handoff.SummaryCAS
	now       func() time.Time
	newID     func(prefix string) string
}

// New binds the service to its ports.
func New(repo handoff.AdminRepository, sources handoff.SourceResolver, opts Options) *Service {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	newID := opts.NewID
	if newID == nil {
		newID = randomID
	}
	return &Service{repo: repo, sources: sources, summaries: opts.Summaries, now: now, newID: newID}
}

// Create persists a requested handoff. A repeated request id, or a repeated
// identical target for the same active source, resolves to the existing record
// instead of creating a second active handoff.
func (s *Service) Create(ctx context.Context, caller handoff.Caller, in handoff.CreateRequest) (handoff.Record, error) {
	if !caller.Admin {
		return handoff.Record{}, handoff.ErrForbidden
	}
	in, err := normalizeCreate(in)
	if err != nil {
		return handoff.Record{}, err
	}
	source, err := s.sources.HandoffSource(ctx, caller, in.SourceLineageID)
	if err != nil {
		if errors.Is(err, handoff.ErrSourceNotBound) {
			return handoff.Record{}, handoff.ErrSourceNotBound
		}
		return handoff.Record{}, fmt.Errorf("无法确认源会话：%w", err)
	}
	if in.RequestID != "" {
		existing, ok, lookupErr := s.repo.HandoffByRequest(ctx, in.RequestID)
		if lookupErr != nil {
			return handoff.Record{}, lookupErr
		}
		if ok {
			return sameRequest(existing, in, source.LineageID)
		}
	}
	active, ok, err := s.repo.ActiveHandoff(ctx, in.SourceLineageID)
	if err != nil {
		return handoff.Record{}, err
	}
	if ok {
		if differs := differingTarget(active, in); differs != "" {
			return handoff.Record{}, fmt.Errorf("%w（%s）", handoff.ErrActiveConflict, differs)
		}
		return active, nil
	}

	now := s.now().UTC()
	record := handoff.Record{
		ID:              s.newID("ho-"),
		RequestID:       in.RequestID,
		Status:          handoff.StatusRequested,
		SourceLineageID: source.LineageID,
		SourceAgent:     source.Agent,
		SourceDeviceID:  source.DeviceID,
		SourceCWD:       source.CWD,
		SourceCopyID:    source.CopyID,
		TargetAgent:     in.TargetAgent,
		TargetDeviceID:  in.TargetDeviceID,
		TargetCwd:       in.TargetCwd,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	event := handoff.Event{
		ID:         s.newID("hev-"),
		HandoffID:  record.ID,
		Action:     handoff.EventCreated,
		ActorID:    caller.Principal,
		DeviceID:   caller.DeviceID,
		FromStatus: "",
		ToStatus:   handoff.StatusRequested,
		CreatedAt:  now,
	}
	if err := s.repo.CreateHandoffWithEvent(ctx, record, event); err != nil {
		// A concurrent retry of the same request is idempotent. Anything else
		// remains a conflict or a storage error.
		if in.RequestID != "" {
			if existing, ok, lookupErr := s.repo.HandoffByRequest(ctx, in.RequestID); lookupErr == nil && ok {
				return sameRequest(existing, in, source.LineageID)
			}
		}
		if errors.Is(err, handoff.ErrActiveConflict) {
			if active, ok, lookupErr := s.repo.ActiveHandoff(ctx, in.SourceLineageID); lookupErr == nil && ok {
				if differingTarget(active, in) == "" {
					return active, nil
				}
			}
			return handoff.Record{}, handoff.ErrActiveConflict
		}
		return handoff.Record{}, err
	}
	return record, nil
}

// Get reads one handoff.
func (s *Service) Get(ctx context.Context, id string) (handoff.Record, error) {
	return s.repo.Handoff(ctx, id)
}

// BySource lists every handoff of a source lineage, newest first.
func (s *Service) BySource(ctx context.Context, sourceLineageID string) ([]handoff.Record, error) {
	if strings.TrimSpace(sourceLineageID) == "" {
		return nil, fmt.Errorf("%w：缺少源会话", handoff.ErrInvalidRequest)
	}
	return s.repo.HandoffsBySource(ctx, strings.TrimSpace(sourceLineageID))
}

// Cancel moves a handoff to cancelled through the shared state machine. It is
// idempotent once cancelled and refuses from target_creating onward.
func (s *Service) Cancel(ctx context.Context, caller handoff.Caller, id string) (handoff.Record, error) {
	if !caller.Admin {
		return handoff.Record{}, handoff.ErrForbidden
	}
	record, err := s.repo.Handoff(ctx, id)
	if err != nil {
		return handoff.Record{}, err
	}
	if record.Status == handoff.StatusCancelled {
		return record, nil
	}
	if record.Status == handoff.StatusFailed {
		return handoff.Record{}, fmt.Errorf("%w：失败的交接不能取消", handoff.ErrConflict)
	}
	if !cancellable(record.Status) {
		return handoff.Record{}, fmt.Errorf("%w（当前 %s）", handoff.ErrCancelTooLate, record.Status)
	}
	now := s.now().UTC()
	next, _, err := handoff.DecideCancelled(record, now)
	if err != nil {
		return handoff.Record{}, err
	}
	event := handoff.Event{
		ID:            s.newID("hev-"),
		HandoffID:     next.ID,
		Action:        handoff.EventCancelled,
		ActorID:       caller.Principal,
		DeviceID:      caller.DeviceID,
		FromStatus:    record.Status,
		ToStatus:      next.Status,
		FailureCode:   next.FailureCode,
		SummarySHA256: next.SummarySHA256,
		CreatedAt:     now,
	}
	if err := s.repo.UpdateHandoffWithEvent(ctx, next, record.Status, event); err != nil {
		if errors.Is(err, handoff.ErrConflict) {
			if latest, getErr := s.repo.Handoff(ctx, id); getErr == nil {
				if latest.Status == handoff.StatusCancelled {
					return latest, nil
				}
				if !cancellable(latest.Status) {
					return handoff.Record{}, fmt.Errorf("%w（当前 %s）", handoff.ErrCancelTooLate, latest.Status)
				}
			}
		}
		return handoff.Record{}, err
	}
	return next, nil
}

// Summary returns the stored body and metadata for an administrator preview.
// The target Runner gets its own scoped read in a later slice.
func (s *Service) Summary(ctx context.Context, caller handoff.Caller, id string) (handoff.SummaryContent, error) {
	if !caller.Admin {
		return handoff.SummaryContent{}, handoff.ErrForbidden
	}
	record, err := s.repo.Handoff(ctx, id)
	if err != nil {
		return handoff.SummaryContent{}, err
	}
	if record.SummarySHA256 == "" {
		return handoff.SummaryContent{}, handoff.ErrSummaryNotFound
	}
	if s.summaries == nil {
		return handoff.SummaryContent{}, errors.New("Hub 未配置摘要内容存储")
	}
	body, err := s.summaries.GetSummary(ctx, record.SummarySHA256)
	if err != nil {
		return handoff.SummaryContent{}, err
	}
	if int64(len(body)) != record.SummaryBytes {
		return handoff.SummaryContent{}, handoff.ErrSummaryCorrupt
	}
	return handoff.SummaryContent{Summary: summaryFromRecord(record), Body: string(body)}, nil
}

// Regenerate moves summary_ready back to summarizing at the same cut. The
// previous summary metadata stays until the source device reports a new one.
// Repeating the call while the new run is already in flight is idempotent.
func (s *Service) Regenerate(ctx context.Context, caller handoff.Caller, id string) (handoff.Record, error) {
	if !caller.Admin {
		return handoff.Record{}, handoff.ErrForbidden
	}
	for attempt := 0; attempt < 3; attempt++ {
		record, err := s.repo.Handoff(ctx, id)
		if err != nil {
			return handoff.Record{}, err
		}
		if record.Status == handoff.StatusSummarizing {
			return record, nil
		}
		now := s.now().UTC()
		next, _, err := handoff.DecideRegenerate(record, now)
		if err != nil {
			return handoff.Record{}, err
		}
		event := handoff.Event{
			ID:            s.newID("hev-"),
			HandoffID:     next.ID,
			Action:        handoff.EventRegenerated,
			ActorID:       caller.Principal,
			DeviceID:      caller.DeviceID,
			FromStatus:    record.Status,
			ToStatus:      next.Status,
			SummarySHA256: record.SummarySHA256,
			CreatedAt:     now,
		}
		if err := s.repo.UpdateHandoffWithEvent(ctx, next, record.Status, event); err != nil {
			if errors.Is(err, handoff.ErrConflict) {
				continue
			}
			return handoff.Record{}, err
		}
		return next, nil
	}
	return handoff.Record{}, handoff.ErrConflict
}

func summaryFromRecord(record handoff.Record) handoff.Summary {
	return handoff.Summary{
		SHA256:               record.SummarySHA256,
		Bytes:                record.SummaryBytes,
		TokensEstimated:      record.SummaryTokensEstimated,
		SkillVersion:         record.SkillVersion,
		RedactionRuleVersion: record.RedactionRuleVersion,
		RedactionCount:       record.RedactionCount,
	}
}

func cancellable(status handoff.Status) bool {
	switch status {
	case handoff.StatusRequested, handoff.StatusPreflighting, handoff.StatusStopping,
		handoff.StatusSummarizing, handoff.StatusSummaryReady:
		return true
	default:
		return false
	}
}

func normalizeCreate(in handoff.CreateRequest) (handoff.CreateRequest, error) {
	in.SourceLineageID = strings.TrimSpace(in.SourceLineageID)
	in.TargetDeviceID = strings.TrimSpace(in.TargetDeviceID)
	in.TargetCwd = strings.TrimSpace(in.TargetCwd)
	in.TargetAgent = strings.ToLower(strings.TrimSpace(in.TargetAgent))
	in.RequestID = strings.TrimSpace(in.RequestID)

	if !validText(in.SourceLineageID, 256) {
		return in, fmt.Errorf("%w：源会话无效", handoff.ErrInvalidRequest)
	}
	if !validText(in.TargetDeviceID, 128) {
		return in, fmt.Errorf("%w：目标设备无效", handoff.ErrInvalidRequest)
	}
	if in.TargetAgent != "codex" {
		return in, fmt.Errorf("%w：首版目标 Agent 仅支持 Codex", handoff.ErrInvalidRequest)
	}
	if in.TargetCwd == "" || len(in.TargetCwd) > 4096 || !absolutePath(in.TargetCwd) || hasControl(in.TargetCwd) {
		return in, fmt.Errorf("%w：目标工作目录必须是绝对路径", handoff.ErrInvalidRequest)
	}
	if in.RequestID != "" && !validText(in.RequestID, 128) {
		return in, fmt.Errorf("%w：请求编号无效", handoff.ErrInvalidRequest)
	}
	return in, nil
}

// validText accepts the same identity shape lineage uses: non-empty, bounded,
// and free of control characters. It deliberately allows '/' inside legacy
// native keys.
func validText(value string, max int) bool {
	if value == "" || len(value) > max {
		return false
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// absolutePath accepts an absolute path for the target Runner's platform, not
// the Hub's. A Hub on one OS may schedule work on another, so filepath.IsAbs
// alone would reject valid Windows or Unix paths from the other side.
func absolutePath(value string) bool {
	if len(value) >= 1 && (value[0] == '/' || value[0] == '\\') {
		// A leading backslash is a rooted drive-relative path on Windows, but
		// a UNC path starts with two. Accept a single leading slash as Unix.
		if value[0] == '\\' && (len(value) < 2 || value[1] != '\\') {
			return false
		}
		return true
	}
	if len(value) >= 3 && ((value[0] >= 'A' && value[0] <= 'Z') || (value[0] >= 'a' && value[0] <= 'z')) &&
		value[1] == ':' && (value[2] == '\\' || value[2] == '/') {
		return true
	}
	return false
}

func hasControl(value string) bool {
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// sameRequest returns the stored record when a retried request carries the
// same source and target, or ErrRequestConflict when the key was reused for a
// different request.
func sameRequest(existing handoff.Record, in handoff.CreateRequest, sourceLineageID string) (handoff.Record, error) {
	if existing.SourceLineageID != sourceLineageID ||
		existing.TargetAgent != in.TargetAgent ||
		existing.TargetDeviceID != in.TargetDeviceID ||
		existing.TargetCwd != in.TargetCwd {
		return handoff.Record{}, handoff.ErrRequestConflict
	}
	return existing, nil
}

// differingTarget names the first target field that differs, or returns empty
// when every target field matches.
func differingTarget(record handoff.Record, in handoff.CreateRequest) string {
	switch {
	case record.TargetAgent != in.TargetAgent:
		return "目标 Agent 不同"
	case record.TargetDeviceID != in.TargetDeviceID:
		return "目标设备不同"
	case record.TargetCwd != in.TargetCwd:
		return "目标工作目录不同"
	default:
		return ""
	}
}

func randomID(prefix string) string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("%s%d", prefix, time.Now().UnixNano())
	}
	return prefix + hex.EncodeToString(buf[:])
}
