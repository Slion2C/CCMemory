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

// TargetLineageCreator creates the empty target lineage for a confirmed
// handoff, and discards it when the confirmation cannot be recorded. app
// implements it through the lineage authority; the Hub service never writes
// protocol_lineages itself.
type TargetLineageCreator interface {
	CreateHandoffTarget(ctx context.Context, caller handoff.Caller, sourceLineageID, targetLineageID, targetAgent, expectedSourceHead string) error
	// DiscardHandoffTarget removes an empty target lineage that no handoff
	// record references. Implementations must refuse a lineage that already has
	// a copy, history or run, so a concurrent bind is never discarded.
	DiscardHandoffTarget(ctx context.Context, caller handoff.Caller, sourceLineageID, targetLineageID, expectedSourceHead string) error
}

// TargetBinder binds a target device's native copy to the target lineage and
// imports its first history window. app implements it through lineage.
type TargetBinder interface {
	BindHandoffTarget(ctx context.Context, in TargetBinding) (copyID string, err error)
}

// Agents is the injected Agent catalogue. The Hub validates source and target
// Agents through it instead of carrying a list of its own; app is the only
// composition root that knows which Agents implement handoff adapters.
type Agents interface {
	Supported(agent string) bool
	Display(agent string) string
}

// TargetBinding is the Hub's request to bind one created target session.
type TargetBinding struct {
	TargetLineageID string
	SourceLineageID string
	DeviceID        string
	handoff.TargetIdentity
	Lines []string
	Head  handoff.HistoryHead
}

// Options supplies deterministic time and IDs in tests, the summary CAS the
// Hub stores bodies in, and the target lineage creator/binder. Production
// leaves Now and NewID nil.
type Options struct {
	Now       func() time.Time
	NewID     func(prefix string) string
	Summaries handoff.SummaryCAS
	Targets   TargetLineageCreator
	Binder    TargetBinder
	Redactor  handoff.Redactor
	Agents    Agents
}

// Service is the Hub-side handoff administrator resource.
type Service struct {
	repo      handoff.AdminRepository
	sources   handoff.SourceResolver
	summaries handoff.SummaryCAS
	targets   TargetLineageCreator
	agents    Agents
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
	return &Service{repo: repo, sources: sources, summaries: opts.Summaries, targets: opts.Targets, agents: opts.Agents, now: now, newID: newID}
}

// Create persists a requested handoff. A repeated request id, or a repeated
// identical target for the same active source, resolves to the existing record
// instead of creating a second active handoff.
func (s *Service) Create(ctx context.Context, caller handoff.Caller, in handoff.CreateRequest) (handoff.Record, error) {
	if !caller.Admin {
		return handoff.Record{}, handoff.ErrForbidden
	}
	in, err := normalizeCreate(in, s.agents)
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
	// A connect-only source kept its conversation and native files on the
	// device. A cross-machine handoff would create an empty target lineage, so
	// refuse before any record or source stop exists.
	if source.ConnectOnly {
		return handoff.Record{}, fmt.Errorf("%w：connect-only 会话仅支持实时遥控，不能跨机交接", handoff.ErrInvalidRequest)
	}
	// Reject an unsupported direction before any record or source stop exists,
	// instead of stopping it and failing during the summary.
	if s.agents == nil || !s.agents.Supported(source.Agent) {
		return handoff.Record{}, fmt.Errorf("%w：不支持的源 Agent %q", handoff.ErrInvalidRequest, source.Agent)
	}
	if source.Agent == in.TargetAgent {
		return handoff.Record{}, fmt.Errorf("%w：源与目标 Agent 不能相同（%s）", handoff.ErrInvalidRequest, source.Agent)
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
		SourceTitle:     source.Title,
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
	if !record.Status.Cancellable() {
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
				if !latest.Status.Cancellable() {
					return handoff.Record{}, fmt.Errorf("%w（当前 %s）", handoff.ErrCancelTooLate, latest.Status)
				}
			}
		}
		return handoff.Record{}, err
	}
	return next, nil
}

// Summary returns the stored body and metadata for an administrator preview.
// DeviceService.Summary is the target Runner's separate scoped read.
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

// Confirm creates the target lineage and moves summary_ready to target_creating.
// The target lineage id is derived from the handoff id, so a repeated or
// racing confirm converges on one lineage instead of creating a second one.
// The record update is guarded by the status it read.
func (s *Service) Confirm(ctx context.Context, caller handoff.Caller, id string) (handoff.Record, error) {
	if !caller.Admin {
		return handoff.Record{}, handoff.ErrForbidden
	}
	var lastRecord handoff.Record
	for attempt := 0; attempt < 3; attempt++ {
		record, err := s.repo.Handoff(ctx, id)
		if err != nil {
			return handoff.Record{}, err
		}
		switch record.Status {
		case handoff.StatusTargetCreating, handoff.StatusReady:
			return record, nil
		case handoff.StatusSummaryReady:
		default:
			return handoff.Record{}, fmt.Errorf("%w：只有 summary_ready 可确认，当前 %q", handoff.ErrInvalidTransition, record.Status)
		}
		// Apply the same path rule the target device's ValidateHandoffBinding
		// applies before any target lineage exists. A record created by an older
		// program or a hand-edited row must not create an unbindable lineage.
		if err := validateTargetBinding(record); err != nil {
			return handoff.Record{}, err
		}
		if record.TargetLineageID == "" {
			record.TargetLineageID = targetLineageID(record)
		}
		lastRecord = record
		if s.targets == nil {
			return handoff.Record{}, errors.New("Hub 未配置目标谱系创建能力")
		}
		if err := s.targets.CreateHandoffTarget(ctx, caller, record.SourceLineageID, record.TargetLineageID, record.TargetAgent, record.SourceHead); err != nil {
			return handoff.Record{}, err
		}
		now := s.now().UTC()
		next, _, err := handoff.DecideConfirmed(record, record.TargetLineageID, now)
		if err != nil {
			return handoff.Record{}, err
		}
		event := handoff.Event{
			ID:            s.newID("hev-"),
			HandoffID:     next.ID,
			Action:        handoff.EventConfirmed,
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
			// The target lineage exists but the handoff record was not advanced.
			// Explicitly roll back the still-unreferenced lineage, leaving the
			// record in its retryable summary_ready state.
			return handoff.Record{}, errors.Join(err, s.discardUnreferencedTarget(ctx, caller, record))
		}
		return next, nil
	}
	// Guarded updates kept losing: keep the target lineage only if another
	// confirmation advanced the record and now references it.
	return handoff.Record{}, errors.Join(handoff.ErrConflict, s.discardUnreferencedTarget(ctx, caller, lastRecord))
}

// Retry resumes a failed handoff at the stage its failure code permits. It is
// what lets a target_bind_failed handoff bind the same native session again
// instead of creating a second one.
func (s *Service) Retry(ctx context.Context, caller handoff.Caller, id string) (handoff.Record, error) {
	if !caller.Admin {
		return handoff.Record{}, handoff.ErrForbidden
	}
	for attempt := 0; attempt < 3; attempt++ {
		record, err := s.repo.Handoff(ctx, id)
		if err != nil {
			return handoff.Record{}, err
		}
		if record.Status != handoff.StatusFailed {
			return handoff.Record{}, fmt.Errorf("%w：只有 failed 可重试，当前 %q", handoff.ErrInvalidTransition, record.Status)
		}
		now := s.now().UTC()
		next, _, err := handoff.DecideRetry(record, now)
		if err != nil {
			return handoff.Record{}, err
		}
		event := handoff.Event{
			ID:            s.newID("hev-"),
			HandoffID:     next.ID,
			Action:        handoff.EventRetried,
			ActorID:       caller.Principal,
			DeviceID:      caller.DeviceID,
			FromStatus:    record.Status,
			ToStatus:      next.Status,
			FailureCode:   record.FailureCode,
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

// targetLineageID is stable for one handoff, so a retried confirmation cannot
// create a second target lineage.
func targetLineageID(record handoff.Record) string {
	return "lin-" + record.ID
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

func normalizeCreate(in handoff.CreateRequest, agents Agents) (handoff.CreateRequest, error) {
	in.SourceLineageID = strings.TrimSpace(in.SourceLineageID)
	in.TargetDeviceID = strings.TrimSpace(in.TargetDeviceID)
	in.TargetCwd = strings.TrimSpace(in.TargetCwd)
	in.TargetAgent = strings.ToLower(strings.TrimSpace(in.TargetAgent))
	in.RequestID = strings.TrimSpace(in.RequestID)

	if !handoff.ValidText(in.SourceLineageID, 256) {
		return in, fmt.Errorf("%w：源会话无效", handoff.ErrInvalidRequest)
	}
	if !handoff.ValidText(in.TargetDeviceID, 128) {
		return in, fmt.Errorf("%w：目标设备无效", handoff.ErrInvalidRequest)
	}
	if agents == nil || !agents.Supported(in.TargetAgent) {
		return in, fmt.Errorf("%w：不支持的目标 Agent %q", handoff.ErrInvalidRequest, in.TargetAgent)
	}
	if in.TargetCwd == "" || !handoff.ValidPath(in.TargetCwd, handoff.MaxHandoffPathBytes) ||
		!absolutePath(in.TargetCwd) {
		return in, fmt.Errorf("%w：目标工作目录必须是绝对路径", handoff.ErrInvalidRequest)
	}
	if in.RequestID != "" && !handoff.ValidText(in.RequestID, 128) {
		return in, fmt.Errorf("%w：请求编号无效", handoff.ErrInvalidRequest)
	}
	return in, nil
}

// validateTargetBinding pre-checks the persisted target fields Confirm requires
// before it creates the target lineage. It mirrors Create's path validation and
// the target device's ValidateHandoffBinding CWD rule (non-empty absolute path,
// up to handoff.MaxHandoffPathBytes, no NUL/control bytes).
func validateTargetBinding(record handoff.Record) error {
	if !handoff.ValidPath(record.TargetCwd, handoff.MaxHandoffPathBytes) || !absolutePath(record.TargetCwd) {
		return fmt.Errorf("%w：目标工作目录必须是绝对路径", handoff.ErrInvalidRequest)
	}
	return nil
}

// discardUnreferencedTarget compensates a confirmation whose target lineage was
// created but whose handoff record could not be advanced. It re-reads the record
// first: once any writer references this target lineage, or the record moved
// into target_creating/ready, the lineage belongs to that writer and is kept.
// A cancelled or failed record that still references no lineage is also safe to
// clean up. Failure to roll back is returned; a later retry stays idempotent on
// the same deterministic lineage id.
func (s *Service) discardUnreferencedTarget(ctx context.Context, caller handoff.Caller, record handoff.Record) error {
	if s.targets == nil || record.TargetLineageID == "" {
		return nil
	}
	current, err := s.repo.Handoff(ctx, record.ID)
	if err != nil {
		return nil
	}
	if current.TargetLineageID != "" {
		return nil
	}
	switch current.Status {
	case handoff.StatusSummaryReady, handoff.StatusCancelled, handoff.StatusFailed:
	default:
		return nil
	}
	if err := s.targets.DiscardHandoffTarget(ctx, caller, current.SourceLineageID, record.TargetLineageID, current.SourceHead); err != nil {
		return fmt.Errorf("回滚未绑定的目标谱系失败：%w", err)
	}
	return nil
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
