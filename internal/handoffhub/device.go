package handoffhub

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"agentrepo/internal/handoff"
)

// DeviceRepository is the storage surface the device-facing service needs.
// Implementations guard the status transition with the expected value, so two
// devices reporting at once cannot both win.
type DeviceRepository interface {
	Handoff(ctx context.Context, id string) (handoff.Record, error)
	UpdateHandoffWithEvent(ctx context.Context, record handoff.Record, expected handoff.Status, event handoff.Event) error
	AssignedHandoffs(ctx context.Context, deviceID string) ([]handoff.Record, error)
}

// DeviceService handles Runner-scoped handoff work. It never accepts an
// administrator caller and only acts for the device recorded on the handoff.
type DeviceService struct {
	repo      DeviceRepository
	summaries handoff.SummaryCAS
	binder    TargetBinder
	redactor  handoff.Redactor
	now       func() time.Time
	newID     func(prefix string) string
}

// NewDevice binds the device service to its storage and summary CAS ports.
func NewDevice(repo DeviceRepository, opts Options) *DeviceService {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	newID := opts.NewID
	if newID == nil {
		newID = randomID
	}
	return &DeviceService{repo: repo, summaries: opts.Summaries, binder: opts.Binder, redactor: opts.Redactor, now: now, newID: newID}
}

// Get reads one handoff for a device that holds a source or target role. The
// source device uses it to decide whether its local cut snapshot is terminal
// and can be removed; it never exposes another device's handoff.
func (s *DeviceService) Get(ctx context.Context, deviceID, id string) (handoff.Record, error) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return handoff.Record{}, handoff.ErrForbidden
	}
	record, err := s.repo.Handoff(ctx, id)
	if err != nil {
		return handoff.Record{}, err
	}
	if record.SourceDeviceID != deviceID && record.TargetDeviceID != deviceID {
		return handoff.Record{}, handoff.ErrWrongDevice
	}
	return record, nil
}

// Assigned returns the active handoffs this device has a role in.
func (s *DeviceService) Assigned(ctx context.Context, deviceID string) ([]handoff.DeviceAssignment, error) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return nil, handoff.ErrForbidden
	}
	records, err := s.repo.AssignedHandoffs(ctx, deviceID)
	if err != nil {
		return nil, err
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].CreatedAt.Equal(records[j].CreatedAt) {
			return records[i].ID < records[j].ID
		}
		return records[i].CreatedAt.Before(records[j].CreatedAt)
	})
	out := make([]handoff.DeviceAssignment, 0, len(records))
	for _, record := range records {
		roles := assignedRoles(record, deviceID)
		if len(roles) == 0 {
			continue
		}
		out = append(out, handoff.DeviceAssignment{Handoff: record, Roles: roles})
	}
	return out, nil
}

func assignedRoles(record handoff.Record, deviceID string) []handoff.Role {
	roles := []handoff.Role{}
	switch record.Status {
	case handoff.StatusRequested, handoff.StatusPreflighting:
		if record.SourceDeviceID == deviceID {
			roles = append(roles, handoff.RoleSource)
		}
		if record.TargetDeviceID == deviceID {
			roles = append(roles, handoff.RoleTarget)
		}
	case handoff.StatusStopping, handoff.StatusSummarizing:
		if record.SourceDeviceID == deviceID {
			roles = append(roles, handoff.RoleSource)
		}
	case handoff.StatusTargetCreating:
		if record.TargetDeviceID == deviceID {
			roles = append(roles, handoff.RoleTarget)
		}
	}
	return roles
}

// ReportPreflight records one side's result. The first report moves requested
// to preflighting; a failure moves the handoff to failed(preflight_failed)
// before any source stop; both passes move it to stopping.
func (s *DeviceService) ReportPreflight(ctx context.Context, deviceID, id string, report handoff.PreflightReport) (handoff.Record, error) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return handoff.Record{}, handoff.ErrForbidden
	}
	if err := report.Validate(); err != nil {
		return handoff.Record{}, err
	}
	for attempt := 0; attempt < 3; attempt++ {
		record, err := s.repo.Handoff(ctx, id)
		if err != nil {
			return handoff.Record{}, err
		}
		if err := requireRoleDevice(record, deviceID, report.Role); err != nil {
			return handoff.Record{}, err
		}
		next, changed, err := applyPreflight(record, report, s.now().UTC())
		if err != nil {
			return handoff.Record{}, err
		}
		if !changed {
			return next, nil
		}
		event := s.event(next, record.Status, report.Role, handoff.EventPreflightReport, deviceID)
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

func applyPreflight(record handoff.Record, report handoff.PreflightReport, now time.Time) (handoff.Record, bool, error) {
	want := handoff.PreflightPassed
	if !report.Passed {
		want = handoff.PreflightFailed
	}
	switch record.Status {
	case handoff.StatusRequested, handoff.StatusPreflighting:
	case handoff.StatusFailed:
		if record.FailureCode == handoff.FailurePreflightFailed && recordedPreflight(record, report.Role) == want {
			return record, false, nil
		}
		return handoff.Record{}, false, handoff.ErrConflict
	default:
		if recordedPreflight(record, report.Role) == want {
			return record, false, nil
		}
		return handoff.Record{}, false, handoff.ErrConflict
	}
	if recordedPreflight(record, report.Role) == want {
		return record, false, nil
	}
	if report.Role == handoff.RoleTarget && report.Passed && record.SourcePreflight != handoff.PreflightPassed {
		return handoff.Record{}, false, fmt.Errorf("%w：源设备预检尚未通过", handoff.ErrConflict)
	}
	next := record
	if next.Status == handoff.StatusRequested {
		var err error
		next, _, err = handoff.DecideStartPreflight(next, now)
		if err != nil {
			return handoff.Record{}, false, err
		}
	}
	next = handoff.RecordPreflight(next, report, now)
	if !report.Passed {
		next, _, err := handoff.DecideFailed(next, handoff.FailurePreflightFailed, report.Message, now)
		return next, true, err
	}
	if next.SourcePreflight == handoff.PreflightPassed && next.TargetPreflight == handoff.PreflightPassed {
		next, _, err := handoff.DecidePreflightPassed(next, now)
		return next, true, err
	}
	return next, true, nil
}

func recordedPreflight(record handoff.Record, role handoff.Role) handoff.PreflightStatus {
	if role == handoff.RoleSource {
		return record.SourcePreflight
	}
	return record.TargetPreflight
}

// ReportStop records the source device's proven stop and source cut. A passing
// report carries the same final head twice: once as stop evidence and once as
// the cut. A failed report records stop_failed and leaves the source locked.
func (s *DeviceService) ReportStop(ctx context.Context, deviceID, id string, report handoff.StopReport) (handoff.Record, error) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return handoff.Record{}, handoff.ErrForbidden
	}
	if err := report.Validate(); err != nil {
		return handoff.Record{}, err
	}
	for attempt := 0; attempt < 3; attempt++ {
		record, err := s.repo.Handoff(ctx, id)
		if err != nil {
			return handoff.Record{}, err
		}
		if err := requireRoleDevice(record, deviceID, report.Role); err != nil {
			return handoff.Record{}, err
		}
		now := s.now().UTC()
		switch record.Status {
		case handoff.StatusFailed:
			if record.FailureCode == handoff.FailureStopFailed {
				return record, nil
			}
			return handoff.Record{}, handoff.ErrConflict
		case handoff.StatusStopping:
			var next handoff.Record
			if report.Passed {
				cut := report.Cut
				cut.SourceDeviceID = record.SourceDeviceID
				next, _, err = handoff.DecideStopped(record, cut, now)
			} else {
				next, _, err = handoff.DecideFailed(record, handoff.FailureStopFailed, report.Message, now)
			}
			if err != nil {
				return handoff.Record{}, err
			}
			event := s.event(next, record.Status, report.Role, handoff.EventStopReport, deviceID)
			if err := s.repo.UpdateHandoffWithEvent(ctx, next, record.Status, event); err != nil {
				if errors.Is(err, handoff.ErrConflict) {
					continue
				}
				return handoff.Record{}, err
			}
			return next, nil
		case handoff.StatusSummarizing, handoff.StatusSummaryReady, handoff.StatusTargetCreating, handoff.StatusReady:
			if record.CutID != "" && record.CutID == report.Cut.CutID &&
				record.SourceHead == report.Cut.SourceHead &&
				record.SourceAdapterVersion == report.Cut.SourceAdapterVersion {
				return record, nil
			}
			return handoff.Record{}, handoff.ErrConflict
		default:
			return handoff.Record{}, handoff.ErrConflict
		}
	}
	return handoff.Record{}, handoff.ErrConflict
}

// UploadSummary stores one source device's summary body in the Hub CAS. The
// device must be the source of a handoff that is currently summarizing, or the
// upload must repeat the digest already recorded for a summary_ready handoff.
func (s *DeviceService) UploadSummary(ctx context.Context, deviceID, id string, body []byte) (handoff.SummaryDigest, error) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return handoff.SummaryDigest{}, handoff.ErrForbidden
	}
	if s.summaries == nil {
		return handoff.SummaryDigest{}, errors.New("Hub 未配置摘要内容存储")
	}
	if len(body) == 0 {
		return handoff.SummaryDigest{}, fmt.Errorf("%w：摘要正文为空", handoff.ErrInvalidRequest)
	}
	if int64(len(body)) > handoff.MaxSummaryBytes {
		return handoff.SummaryDigest{}, fmt.Errorf("%w：摘要正文超过 %d 字节", handoff.ErrInvalidRequest, handoff.MaxSummaryBytes)
	}
	if err := handoff.ValidateSummary(string(body)); err != nil {
		return handoff.SummaryDigest{}, fmt.Errorf("%w：%v", handoff.ErrInvalidRequest, err)
	}
	// The Hub never trusts the source device's redaction alone. Applying the
	// shared rules again must be a no-op; any change means sensitive content
	// survived the source pass and must not be stored.
	if _, _, err := s.verifySummaryRedaction(body); err != nil {
		return handoff.SummaryDigest{}, err
	}
	record, err := s.repo.Handoff(ctx, id)
	if err != nil {
		return handoff.SummaryDigest{}, err
	}
	if record.SourceDeviceID != deviceID {
		return handoff.SummaryDigest{}, handoff.ErrWrongDevice
	}
	switch record.Status {
	case handoff.StatusSummarizing:
	case handoff.StatusSummaryReady:
		if record.SummarySHA256 == "" {
			return handoff.SummaryDigest{}, handoff.ErrConflict
		}
	default:
		return handoff.SummaryDigest{}, handoff.ErrConflict
	}
	digest, err := s.summaries.PutSummary(ctx, body)
	if err != nil {
		return handoff.SummaryDigest{}, err
	}
	if record.Status == handoff.StatusSummaryReady && record.SummarySHA256 != digest.SHA256 {
		return handoff.SummaryDigest{}, handoff.ErrConflict
	}
	return digest, nil
}

// ReportSummary records the validated summary metadata or one of the two fixed
// summary failures. A repeated report for the state it already produced is
// idempotent and writes no second event.
func (s *DeviceService) ReportSummary(ctx context.Context, deviceID, id string, report handoff.SummaryReport) (handoff.Record, error) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return handoff.Record{}, handoff.ErrForbidden
	}
	if err := report.Validate(); err != nil {
		return handoff.Record{}, err
	}
	for attempt := 0; attempt < 3; attempt++ {
		record, err := s.repo.Handoff(ctx, id)
		if err != nil {
			return handoff.Record{}, err
		}
		if err := requireRoleDevice(record, deviceID, report.Role); err != nil {
			return handoff.Record{}, err
		}
		next, changed, err := s.applySummary(ctx, record, report, s.now().UTC())
		if err != nil {
			return handoff.Record{}, err
		}
		if !changed {
			return next, nil
		}
		event := s.summaryEvent(next, record.Status, report, deviceID)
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

func (s *DeviceService) applySummary(ctx context.Context, record handoff.Record, report handoff.SummaryReport, now time.Time) (handoff.Record, bool, error) {
	switch record.Status {
	case handoff.StatusSummarizing:
		if !report.Passed {
			next, _, err := handoff.DecideFailed(record, report.FailureCode, report.Message, now)
			return next, true, err
		}
		ruleVersion, count, err := s.requireStoredSummary(ctx, report.Summary)
		if err != nil {
			return handoff.Record{}, false, err
		}
		next, _, err := handoff.DecideSummarized(record, report.Summary, now)
		if err != nil {
			return handoff.Record{}, false, err
		}
		next.HubRedactionRuleVersion = ruleVersion
		next.HubRedactionCount = count
		return next, true, nil
	case handoff.StatusSummaryReady:
		if report.Passed && summaryMatchesRecord(report.Summary, record) {
			return record, false, nil
		}
		return handoff.Record{}, false, handoff.ErrConflict
	case handoff.StatusFailed:
		if !report.Passed && record.FailureCode == report.FailureCode {
			return record, false, nil
		}
		return handoff.Record{}, false, handoff.ErrConflict
	default:
		if report.Passed && summaryMatchesRecord(report.Summary, record) {
			return record, false, nil
		}
		return handoff.Record{}, false, handoff.ErrConflict
	}
}

// requireStoredSummary proves the body named by the report is already in the
// CAS with the recorded size and structure, and re-applies the Hub-side
// redaction rules. The Hub never trusts source-side validation alone. It
// returns the rule version and marker count to record as Hub-side provenance.
func (s *DeviceService) requireStoredSummary(ctx context.Context, summary handoff.Summary) (string, int, error) {
	if s.summaries == nil {
		return "", 0, errors.New("Hub 未配置摘要内容存储")
	}
	body, err := s.summaries.GetSummary(ctx, summary.SHA256)
	if err != nil {
		return "", 0, fmt.Errorf("%w：摘要正文未上传（%v）", handoff.ErrInvalidRequest, err)
	}
	if int64(len(body)) != summary.Bytes {
		return "", 0, fmt.Errorf("%w：摘要大小与正文不符", handoff.ErrInvalidRequest)
	}
	if err := handoff.ValidateSummary(string(body)); err != nil {
		return "", 0, fmt.Errorf("%w：%v", handoff.ErrInvalidRequest, err)
	}
	return s.verifySummaryRedaction(body)
}

// verifySummaryRedaction replays the injected text rules on a stored body. A
// change means the source pass missed sensitive content, so the Hub rejects the
// body instead of storing it. The count records the redaction markers the Hub
// independently observed. A missing redactor fails closed.
func (s *DeviceService) verifySummaryRedaction(body []byte) (string, int, error) {
	if s.redactor == nil {
		return "", 0, errors.New("Hub 未配置脱敏规则，拒绝保存摘要")
	}
	text := string(body)
	if redacted := s.redactor.Text(text); redacted != text {
		return "", 0, fmt.Errorf("%w：摘要仍含未脱敏的敏感内容", handoff.ErrInvalidRequest)
	}
	return s.redactor.RuleVersion(), strings.Count(text, "[REDACTED:"), nil
}

func summaryMatchesRecord(summary handoff.Summary, record handoff.Record) bool {
	return record.SummarySHA256 == summary.SHA256 &&
		record.SummaryBytes == summary.Bytes &&
		record.SummaryTokensEstimated == summary.TokensEstimated &&
		record.SkillVersion == summary.SkillVersion &&
		record.RedactionRuleVersion == summary.RedactionRuleVersion &&
		record.RedactionCount == summary.RedactionCount
}

func (s *DeviceService) summaryEvent(record handoff.Record, from handoff.Status, report handoff.SummaryReport, deviceID string) handoff.Event {
	event := s.event(record, from, handoff.RoleSource, handoff.EventSummaryReport, deviceID)
	event.SummarySHA256 = ""
	if report.Passed {
		event.SummarySHA256 = report.Summary.SHA256
	}
	return event
}

// Summary returns the summary body to the target device only. The Hub has
// already validated the body when the source reported it, so this is a scoped
// read and not a second write authority.
func (s *DeviceService) Summary(ctx context.Context, deviceID, id string) (handoff.SummaryContent, error) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return handoff.SummaryContent{}, handoff.ErrForbidden
	}
	record, err := s.repo.Handoff(ctx, id)
	if err != nil {
		return handoff.SummaryContent{}, err
	}
	if record.TargetDeviceID != deviceID {
		return handoff.SummaryContent{}, handoff.ErrWrongDevice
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

// ReportTarget records the target device's creation result. A passing report
// must carry the exact injection message the Hub derives from the stored
// summary; the Hub then binds the copy, imports the first history window and
// marks the handoff ready. A bind failure keeps the target lineage and the
// native identity so the same session can be bound again, never recreated.
func (s *DeviceService) ReportTarget(ctx context.Context, deviceID, id string, report handoff.TargetReport) (handoff.Record, error) {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return handoff.Record{}, handoff.ErrForbidden
	}
	if err := report.Validate(); err != nil {
		return handoff.Record{}, err
	}
	for attempt := 0; attempt < 3; attempt++ {
		record, err := s.repo.Handoff(ctx, id)
		if err != nil {
			return handoff.Record{}, err
		}
		if record.TargetDeviceID != deviceID {
			return handoff.Record{}, handoff.ErrWrongDevice
		}
		if !report.Passed {
			next, changed, err := targetFailure(record, report, s.now().UTC())
			if err != nil {
				return handoff.Record{}, err
			}
			if !changed {
				return next, nil
			}
			event := s.targetEvent(next, record.Status, deviceID)
			if err := s.repo.UpdateHandoffWithEvent(ctx, next, record.Status, event); err != nil {
				if errors.Is(err, handoff.ErrConflict) {
					continue
				}
				return handoff.Record{}, err
			}
			return next, nil
		}
		switch record.Status {
		case handoff.StatusReady:
			if record.TargetThreadID == report.ThreadID && record.TargetNativeKey == report.NativeKey {
				return record, nil
			}
			return handoff.Record{}, handoff.ErrConflict
		case handoff.StatusFailed:
			if record.FailureCode == handoff.FailureTargetBindFailed &&
				(record.TargetThreadID == "" || record.TargetThreadID == report.ThreadID) {
				return record, nil
			}
			return handoff.Record{}, handoff.ErrConflict
		case handoff.StatusTargetCreating:
		default:
			return handoff.Record{}, handoff.ErrConflict
		}
		if record.TargetThreadID != "" && record.TargetThreadID != report.ThreadID {
			return handoff.Record{}, handoff.ErrConflict
		}
		if err := s.requireInjection(ctx, record, report); err != nil {
			return handoff.Record{}, err
		}
		if s.binder == nil {
			return handoff.Record{}, errors.New("Hub 未配置目标绑定能力")
		}
		copyID, bindErr := s.binder.BindHandoffTarget(ctx, TargetBinding{
			TargetLineageID: record.TargetLineageID,
			SourceLineageID: record.SourceLineageID,
			DeviceID:        deviceID,
			TargetIdentity:  report.TargetIdentity,
			Lines:           report.Lines,
			Head:            report.Head,
		})
		now := s.now().UTC()
		if bindErr != nil {
			next := record
			next.TargetThreadID = report.ThreadID
			next.TargetNativeKey = report.NativeKey
			next.TargetHomeID = report.HomeID
			next.TargetFileInstanceID = report.FileInstanceID
			next.TargetNativePath = report.NativePath
			next, _, err = handoff.DecideFailed(next, handoff.FailureTargetBindFailed, handoff.TruncateMessage(bindErr.Error(), 1024), now)
			if err != nil {
				return handoff.Record{}, err
			}
			event := s.targetEvent(next, record.Status, deviceID)
			if err := s.repo.UpdateHandoffWithEvent(ctx, next, record.Status, event); err != nil {
				if errors.Is(err, handoff.ErrConflict) {
					continue
				}
				return handoff.Record{}, err
			}
			return next, nil
		}
		next := record
		next.TargetCopyID = copyID
		next.TargetThreadID = report.ThreadID
		next.TargetNativeKey = report.NativeKey
		next.TargetHomeID = report.HomeID
		next.TargetFileInstanceID = report.FileInstanceID
		next.TargetNativePath = report.NativePath
		// Persist the read-only first turn evidence. Recovered is already
		// required for a passed report; TurnStatus distinguishes a completed
		// acknowledgement from a timeout that recovered through resume.
		next.TargetTurnStatus = report.TurnStatus
		next.TargetRecovered = report.Recovered
		next, _, err = handoff.DecideTargetReady(next, now)
		if err != nil {
			return handoff.Record{}, err
		}
		event := s.targetEvent(next, record.Status, deviceID)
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

// targetFailure writes a target creation failure. Repeating the same durable
// failure is idempotent. The report's native identity and creation proof are
// recorded before the state transition so a later retry can decide between
// reusing the existing thread, creating again, or staying locked.
func targetFailure(record handoff.Record, report handoff.TargetReport, now time.Time) (handoff.Record, bool, error) {
	switch record.Status {
	case handoff.StatusTargetCreating:
		next := record
		if report.ThreadID != "" {
			next.TargetThreadID = report.ThreadID
		}
		if report.NativeKey != "" {
			next.TargetNativeKey = report.NativeKey
		}
		if report.NativePath != "" {
			next.TargetNativePath = report.NativePath
		}
		if report.HomeID != "" {
			next.TargetHomeID = report.HomeID
		}
		if report.FileInstanceID != "" {
			next.TargetFileInstanceID = report.FileInstanceID
		}
		if report.CWD != "" {
			next.TargetCwd = report.CWD
		}
		if report.TurnStatus != "" {
			next.TargetTurnStatus = report.TurnStatus
		}
		if report.Recovered {
			next.TargetRecovered = true
		}
		next.TargetCreateProof = targetCreateProof(report)
		next, _, err := handoff.DecideFailed(next, report.FailureCode, handoff.TruncateMessage(report.Message, 1024), now)
		return next, true, err
	case handoff.StatusFailed:
		if record.FailureCode == report.FailureCode {
			return record, false, nil
		}
		return handoff.Record{}, false, handoff.ErrConflict
	default:
		return handoff.Record{}, false, handoff.ErrConflict
	}
}

// targetCreateProof normalizes a failure report for retry planning. A creation
// failure without a proof is unknown, never implicitly not_started; a bind
// failure always names an existing thread.
func targetCreateProof(report handoff.TargetReport) handoff.TargetCreateProof {
	proof := report.CreateProof
	if proof == "" {
		if report.FailureCode == handoff.FailureTargetBindFailed {
			return handoff.TargetCreateProofThreadExists
		}
		return handoff.TargetCreateProofUnknown
	}
	if report.FailureCode == handoff.FailureTargetBindFailed &&
		proof != handoff.TargetCreateProofThreadExists {
		return handoff.TargetCreateProofThreadExists
	}
	return proof
}

// requireInjection derives the exact first user message from the stored
// summary record and refuses a report whose message differs.
func (s *DeviceService) requireInjection(ctx context.Context, record handoff.Record, report handoff.TargetReport) error {
	if s.summaries == nil {
		return errors.New("Hub 未配置摘要内容存储")
	}
	body, err := s.summaries.GetSummary(ctx, record.SummarySHA256)
	if err != nil {
		return fmt.Errorf("%w：无法读取摘要正文（%v）", handoff.ErrConflict, err)
	}
	if int64(len(body)) != record.SummaryBytes {
		return fmt.Errorf("%w：摘要正文与记录不一致", handoff.ErrConflict)
	}
	want := handoff.InjectionMessage(record, string(body))
	if report.InjectedMessage != want {
		return fmt.Errorf("%w：目标会话注入消息与摘要不一致", handoff.ErrConflict)
	}
	// Verify the first user message in the history the Hub is about to import,
	// not just the text the device claims to have sent. History lines are
	// platform records redacted by the lineage reader, so compare against the
	// same redaction of the derived message.
	if s.redactor == nil {
		return errors.New("Hub 未配置脱敏规则，拒绝绑定目标会话")
	}
	first, ok := handoff.FirstUserMessage(report.Lines)
	if !ok || first != s.redactor.Text(want) {
		return fmt.Errorf("%w：目标会话首条用户消息不是注入消息", handoff.ErrConflict)
	}
	return nil
}

func (s *DeviceService) targetEvent(record handoff.Record, from handoff.Status, deviceID string) handoff.Event {
	return handoff.Event{
		ID:            s.newID("hev-"),
		HandoffID:     record.ID,
		Action:        handoff.EventTargetReport,
		ActorID:       "device:" + deviceID + ":target",
		DeviceID:      deviceID,
		FromStatus:    from,
		ToStatus:      record.Status,
		FailureCode:   record.FailureCode,
		SummarySHA256: record.SummarySHA256,
		CreatedAt:     record.UpdatedAt,
	}
}

func requireRoleDevice(record handoff.Record, deviceID string, role handoff.Role) error {
	switch role {
	case handoff.RoleSource:
		if record.SourceDeviceID != deviceID {
			return handoff.ErrWrongDevice
		}
	case handoff.RoleTarget:
		if record.TargetDeviceID != deviceID {
			return handoff.ErrWrongDevice
		}
	default:
		return handoff.ErrInvalidRequest
	}
	return nil
}

func (s *DeviceService) event(record handoff.Record, from handoff.Status, role handoff.Role, action handoff.EventAction, deviceID string) handoff.Event {
	return handoff.Event{
		ID:            s.newID("hev-"),
		HandoffID:     record.ID,
		Action:        action,
		ActorID:       "device:" + deviceID + ":" + string(role),
		DeviceID:      deviceID,
		FromStatus:    from,
		ToStatus:      record.Status,
		FailureCode:   record.FailureCode,
		SummarySHA256: record.SummarySHA256,
		CreatedAt:     record.UpdatedAt,
	}
}
