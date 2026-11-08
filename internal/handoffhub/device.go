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
	return &DeviceService{repo: repo, summaries: opts.Summaries, now: now, newID: newID}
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
		if err := s.requireStoredSummary(ctx, report.Summary); err != nil {
			return handoff.Record{}, false, err
		}
		next, _, err := handoff.DecideSummarized(record, report.Summary, now)
		return next, true, err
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
// CAS with the recorded size and structure. The Hub never trusts source-side
// validation alone.
func (s *DeviceService) requireStoredSummary(ctx context.Context, summary handoff.Summary) error {
	if s.summaries == nil {
		return errors.New("Hub 未配置摘要内容存储")
	}
	body, err := s.summaries.GetSummary(ctx, summary.SHA256)
	if err != nil {
		return fmt.Errorf("%w：摘要正文未上传（%v）", handoff.ErrInvalidRequest, err)
	}
	if int64(len(body)) != summary.Bytes {
		return fmt.Errorf("%w：摘要大小与正文不符", handoff.ErrInvalidRequest)
	}
	if err := handoff.ValidateSummary(string(body)); err != nil {
		return fmt.Errorf("%w：%v", handoff.ErrInvalidRequest, err)
	}
	return nil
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
