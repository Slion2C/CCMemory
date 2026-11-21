package handoffhub_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffhub"
)

var testNow = time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)

// testHubAgents is the Agent catalogue the Hub tests inject. Production uses
// app's adapter registry.
type testHubAgents struct{}

func (testHubAgents) Supported(agent string) bool {
	return agent == "claude" || agent == "codex"
}

func (testHubAgents) Display(agent string) string {
	switch agent {
	case "claude":
		return "Claude"
	case "codex":
		return "Codex"
	default:
		return agent
	}
}

type fakeRepo struct {
	records map[string]handoff.Record
	events  []handoff.Event
	active  map[string]string
	// updateFailures makes the next N guarded updates fail without changing the
	// record, exercising the confirm compensation path.
	updateFailures int
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{records: map[string]handoff.Record{}, active: map[string]string{}}
}

func (f *fakeRepo) CreateHandoff(_ context.Context, record handoff.Record) error {
	if _, ok := f.records[record.ID]; ok {
		return handoff.ErrActiveConflict
	}
	f.records[record.ID] = record
	if record.Status.Active() {
		if _, ok := f.active[record.SourceLineageID]; ok {
			return handoff.ErrActiveConflict
		}
		f.active[record.SourceLineageID] = record.ID
	}
	return nil
}

func (f *fakeRepo) Handoff(_ context.Context, id string) (handoff.Record, error) {
	record, ok := f.records[id]
	if !ok {
		return handoff.Record{}, handoff.ErrNotFound
	}
	return record, nil
}

func (f *fakeRepo) HandoffsBySource(_ context.Context, source string) ([]handoff.Record, error) {
	out := []handoff.Record{}
	for _, record := range f.records {
		if record.SourceLineageID == source {
			out = append(out, record)
		}
	}
	return out, nil
}

func (f *fakeRepo) ActiveHandoff(_ context.Context, source string) (handoff.Record, bool, error) {
	id, ok := f.active[source]
	if !ok {
		return handoff.Record{}, false, nil
	}
	return f.records[id], true, nil
}

func (f *fakeRepo) AssignedHandoffs(_ context.Context, deviceID string) ([]handoff.Record, error) {
	out := []handoff.Record{}
	for _, record := range f.records {
		if !record.Status.Active() {
			continue
		}
		if record.SourceDeviceID == deviceID || record.TargetDeviceID == deviceID {
			out = append(out, record)
		}
	}
	return out, nil
}

func (f *fakeRepo) HandoffByRequest(_ context.Context, requestID string) (handoff.Record, bool, error) {
	if requestID == "" {
		return handoff.Record{}, false, nil
	}
	for _, record := range f.records {
		if record.RequestID == requestID {
			return record, true, nil
		}
	}
	return handoff.Record{}, false, nil
}

func (f *fakeRepo) UpdateHandoff(_ context.Context, record handoff.Record) error {
	if _, ok := f.records[record.ID]; !ok {
		return handoff.ErrNotFound
	}
	f.records[record.ID] = record
	return nil
}

func (f *fakeRepo) CreateHandoffWithEvent(_ context.Context, record handoff.Record, event handoff.Event) error {
	if record.RequestID != "" {
		for _, existing := range f.records {
			if existing.RequestID == record.RequestID {
				return handoff.ErrRequestConflict
			}
		}
	}
	if record.Status.Active() {
		if _, ok := f.active[record.SourceLineageID]; ok {
			return handoff.ErrActiveConflict
		}
		f.active[record.SourceLineageID] = record.ID
	}
	f.records[record.ID] = record
	f.events = append(f.events, event)
	return nil
}

func (f *fakeRepo) UpdateHandoffWithEvent(_ context.Context, record handoff.Record, expected handoff.Status, event handoff.Event) error {
	current, ok := f.records[record.ID]
	if !ok {
		return handoff.ErrNotFound
	}
	if current.Status != expected {
		return handoff.ErrConflict
	}
	if f.updateFailures > 0 {
		f.updateFailures--
		return fmt.Errorf("注入的更新失败")
	}
	f.records[record.ID] = record
	if !record.Status.Active() {
		delete(f.active, record.SourceLineageID)
	}
	f.events = append(f.events, event)
	return nil
}

type fakeSources struct {
	sources map[string]handoff.Source
	err     error
}

func (f *fakeSources) HandoffSource(_ context.Context, _ handoff.Caller, id string) (handoff.Source, error) {
	if f.err != nil {
		return handoff.Source{}, f.err
	}
	source, ok := f.sources[id]
	if !ok {
		return handoff.Source{}, handoff.ErrSourceNotBound
	}
	return source, nil
}

var admin = handoff.Caller{Principal: "admin-1", DeviceID: "dev-admin", Admin: true, Repos: []string{"*"}}

func newService(t *testing.T) (*handoffhub.Service, *fakeRepo, *fakeSources) {
	t.Helper()
	repo := newFakeRepo()
	sources := &fakeSources{sources: map[string]handoff.Source{
		"lin-source": {LineageID: "lin-source", Agent: "claude", DeviceID: "dev-source"},
	}}
	next := 0
	service := handoffhub.New(repo, sources, handoffhub.Options{
		Agents: testHubAgents{},
		Now:    func() time.Time { return testNow },
		NewID: func(prefix string) string {
			next++
			return fmt.Sprintf("%s%d", prefix, next)
		},
	})
	return service, repo, sources
}

func newServiceWithCAS(t *testing.T, cas handoff.SummaryCAS) (*handoffhub.Service, *fakeRepo) {
	t.Helper()
	repo := newFakeRepo()
	sources := &fakeSources{sources: map[string]handoff.Source{
		"lin-source": {LineageID: "lin-source", Agent: "claude", DeviceID: "dev-source"},
	}}
	next := 0
	service := handoffhub.New(repo, sources, handoffhub.Options{
		Agents:    testHubAgents{},
		Now:       func() time.Time { return testNow },
		Summaries: cas,
		NewID: func(prefix string) string {
			next++
			return fmt.Sprintf("%s%d", prefix, next)
		},
	})
	return service, repo
}

func validRequest() handoff.CreateRequest {
	return handoff.CreateRequest{
		SourceLineageID: "lin-source",
		TargetDeviceID:  "dev-target",
		TargetCwd:       "/work/repo",
		TargetAgent:     "codex",
		RequestID:       "req-1",
	}
}

func TestCreatePersistsRequestAndAudit(t *testing.T) {
	service, repo, _ := newService(t)
	record, err := service.Create(context.Background(), admin, validRequest())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if record.ID == "" || record.Status != handoff.StatusRequested {
		t.Fatalf("record = %+v", record)
	}
	if record.SourceAgent != "claude" || record.SourceDeviceID != "dev-source" {
		t.Fatalf("source not resolved: %+v", record)
	}
	if record.TargetAgent != "codex" || record.TargetDeviceID != "dev-target" || record.TargetCwd != "/work/repo" {
		t.Fatalf("target not recorded: %+v", record)
	}
	if record.RequestID != "req-1" || !record.CreatedAt.Equal(testNow) {
		t.Fatalf("request metadata = %+v", record)
	}
	if len(repo.events) != 1 {
		t.Fatalf("events = %d, want 1", len(repo.events))
	}
	event := repo.events[0]
	if event.Action != handoff.EventCreated || event.HandoffID != record.ID ||
		event.ActorID != "admin-1" || event.DeviceID != "dev-admin" ||
		event.FromStatus != "" || event.ToStatus != handoff.StatusRequested {
		t.Fatalf("audit event = %+v", event)
	}
}

func TestCreateRequiresAdmin(t *testing.T) {
	service, repo, _ := newService(t)
	_, err := service.Create(context.Background(), handoff.Caller{Principal: "user"}, validRequest())
	if !errors.Is(err, handoff.ErrForbidden) {
		t.Fatalf("err = %v", err)
	}
	if len(repo.records) != 0 {
		t.Fatal("non-admin created a record")
	}
}

func TestCreateValidatesFields(t *testing.T) {
	cases := map[string]func(*handoff.CreateRequest){
		"missing source":  func(q *handoff.CreateRequest) { q.SourceLineageID = "" },
		"missing device":  func(q *handoff.CreateRequest) { q.TargetDeviceID = "" },
		"missing cwd":     func(q *handoff.CreateRequest) { q.TargetCwd = "" },
		"relative cwd":    func(q *handoff.CreateRequest) { q.TargetCwd = "work/repo" },
		"nul cwd":         func(q *handoff.CreateRequest) { q.TargetCwd = "/work/\x00repo" },
		"too long cwd":    func(q *handoff.CreateRequest) { q.TargetCwd = "/" + strings.Repeat("a", handoff.MaxHandoffPathBytes) },
		"unknown agent":   func(q *handoff.CreateRequest) { q.TargetAgent = "mystery" },
		"same as source":  func(q *handoff.CreateRequest) { q.TargetAgent = "claude" },
		"long request id": func(q *handoff.CreateRequest) { q.RequestID = string(make([]byte, 200)) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			service, repo, _ := newService(t)
			q := validRequest()
			mutate(&q)
			if _, err := service.Create(context.Background(), admin, q); !errors.Is(err, handoff.ErrInvalidRequest) {
				t.Fatalf("err = %v", err)
			}
			if len(repo.records) != 0 {
				t.Fatal("invalid request wrote a record")
			}
		})
	}
}

// P1-10: creation already accepted 4096-byte target paths; this pins that a
// >256-byte absolute CWD still creates the record, since binding now applies the
// same path rule instead of the old 256-byte identity cap.
func TestCreateAcceptsLongCwd(t *testing.T) {
	service, repo, _ := newService(t)
	request := validRequest()
	request.TargetCwd = "/work/" + strings.Repeat("a", 300)
	record, err := service.Create(context.Background(), admin, request)
	if err != nil {
		t.Fatalf("create with 300-byte cwd: %v", err)
	}
	if record.TargetCwd != request.TargetCwd || len(repo.records) != 1 {
		t.Fatalf("record = %+v records=%d", record, len(repo.records))
	}
}

func TestCreateRejectsUnboundSource(t *testing.T) {
	service, repo, _ := newService(t)
	q := validRequest()
	q.SourceLineageID = "missing"
	if _, err := service.Create(context.Background(), admin, q); !errors.Is(err, handoff.ErrSourceNotBound) {
		t.Fatalf("err = %v", err)
	}
	if len(repo.records) != 0 {
		t.Fatal("unbound source wrote a record")
	}
}

// TestCreateRejectsConnectOnlySource pins P0-4: a connect-only lineage never
// uploaded its conversation, so a cross-machine handoff target would be empty.
// It is a terminal request error, refused before any record or source stop.
func TestCreateRejectsConnectOnlySource(t *testing.T) {
	service, repo, sources := newService(t)
	sources.sources["lin-connect"] = handoff.Source{
		LineageID: "lin-connect", Agent: "claude", DeviceID: "dev-source", ConnectOnly: true,
	}
	q := validRequest()
	q.SourceLineageID = "lin-connect"
	_, err := service.Create(context.Background(), admin, q)
	if !errors.Is(err, handoff.ErrInvalidRequest) {
		t.Fatalf("connect-only handoff = %v, want ErrInvalidRequest", err)
	}
	if len(repo.records) != 0 || len(repo.events) != 0 {
		t.Fatalf("connect-only source created a handoff: records=%d events=%d", len(repo.records), len(repo.events))
	}
}

func TestCreateIsIdempotentByRequestID(t *testing.T) {
	service, repo, _ := newService(t)
	first, err := service.Create(context.Background(), admin, validRequest())
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	second, err := service.Create(context.Background(), admin, validRequest())
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if first.ID != second.ID {
		t.Fatalf("ids differ: %s vs %s", first.ID, second.ID)
	}
	if len(repo.records) != 1 || len(repo.events) != 1 {
		t.Fatalf("records=%d events=%d", len(repo.records), len(repo.events))
	}

	changed := validRequest()
	changed.TargetCwd = "/work/other"
	if _, err := service.Create(context.Background(), admin, changed); !errors.Is(err, handoff.ErrRequestConflict) {
		t.Fatalf("reused request id err = %v", err)
	}
}

func TestCreateIsIdempotentForSameActiveTarget(t *testing.T) {
	service, repo, _ := newService(t)
	first, err := service.Create(context.Background(), admin, validRequest())
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	repeat := validRequest()
	repeat.RequestID = ""
	second, err := service.Create(context.Background(), admin, repeat)
	if err != nil {
		t.Fatalf("repeat: %v", err)
	}
	if first.ID != second.ID {
		t.Fatalf("ids differ: %s vs %s", first.ID, second.ID)
	}

	other := validRequest()
	other.RequestID = ""
	other.TargetDeviceID = "dev-other"
	if _, err := service.Create(context.Background(), admin, other); !errors.Is(err, handoff.ErrActiveConflict) {
		t.Fatalf("different target err = %v", err)
	}
	if len(repo.records) != 1 {
		t.Fatalf("records = %d", len(repo.records))
	}
}

func TestCancelMovesThroughSummaryReadyAndIsIdempotent(t *testing.T) {
	service, repo, _ := newService(t)
	record, err := service.Create(context.Background(), admin, validRequest())
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	cancelled, err := service.Cancel(context.Background(), admin, record.ID)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if cancelled.Status != handoff.StatusCancelled {
		t.Fatalf("status = %q", cancelled.Status)
	}
	if len(repo.events) != 2 {
		t.Fatalf("events = %d, want 2", len(repo.events))
	}
	event := repo.events[1]
	if event.Action != handoff.EventCancelled || event.FromStatus != handoff.StatusRequested ||
		event.ToStatus != handoff.StatusCancelled || event.ActorID != "admin-1" {
		t.Fatalf("cancel event = %+v", event)
	}

	again, err := service.Cancel(context.Background(), admin, record.ID)
	if err != nil {
		t.Fatalf("repeat cancel: %v", err)
	}
	if again.ID != record.ID || again.Status != handoff.StatusCancelled {
		t.Fatalf("repeat = %+v", again)
	}
	if len(repo.events) != 2 {
		t.Fatalf("repeat cancel wrote an event: %d", len(repo.events))
	}
}

func TestCancelRejectsTargetCreatingAndLater(t *testing.T) {
	for _, status := range []handoff.Status{handoff.StatusTargetCreating, handoff.StatusReady, handoff.StatusFailed} {
		t.Run(string(status), func(t *testing.T) {
			service, repo, _ := newService(t)
			record, err := service.Create(context.Background(), admin, validRequest())
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			record.Status = status
			if status == handoff.StatusTargetCreating {
				record.TargetLineageID = "lin-target"
			}
			if status == handoff.StatusFailed {
				record.FailureCode = handoff.FailurePreflightFailed
				record.FailureMessage = "离线"
			}
			if err := repo.UpdateHandoff(context.Background(), record); err != nil {
				t.Fatalf("prepare: %v", err)
			}
			before := len(repo.events)
			want := handoff.ErrCancelTooLate
			if status == handoff.StatusFailed {
				want = handoff.ErrConflict
			}
			if _, err := service.Cancel(context.Background(), admin, record.ID); !errors.Is(err, want) {
				t.Fatalf("err = %v, want %v", err, want)
			}
			if len(repo.events) != before {
				t.Fatal("rejected cancel wrote an event")
			}
		})
	}
}

func TestCancelRejectsNonAdmin(t *testing.T) {
	service, _, _ := newService(t)
	record, err := service.Create(context.Background(), admin, validRequest())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := service.Cancel(context.Background(), handoff.Caller{Principal: "user"}, record.ID); !errors.Is(err, handoff.ErrForbidden) {
		t.Fatalf("err = %v", err)
	}
}

func TestAdminSummaryPreviewRequiresSummaryAndAdmin(t *testing.T) {
	cas := newFakeSummaryCAS()
	service, repo := newServiceWithCAS(t, cas)
	body := []byte(validSummaryBody)
	if _, err := cas.PutSummary(context.Background(), body); err != nil {
		t.Fatalf("put: %v", err)
	}
	record := deviceRecord(handoff.StatusSummaryReady)
	record.SummarySHA256 = summaryMetadataFor(validSummaryBody).SHA256
	record.SummaryBytes = int64(len(body))
	record.SummaryTokensEstimated = handoff.EstimateTokens(int64(len(body)))
	record.SkillVersion = strings.Repeat("a", 64)
	record.RedactionRuleVersion = "redact-v1"
	record.RedactionCount = 2
	repo.records[record.ID] = record

	if _, err := service.Summary(context.Background(), handoff.Caller{Principal: "user"}, record.ID); !errors.Is(err, handoff.ErrForbidden) {
		t.Fatalf("non-admin err = %v", err)
	}
	got, err := service.Summary(context.Background(), admin, record.ID)
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if got.Body != validSummaryBody || got.Summary.SHA256 != record.SummarySHA256 ||
		got.Summary.RedactionCount != 2 {
		t.Fatalf("content = %+v", got)
	}

	missing := deviceRecord(handoff.StatusSummarizing)
	repo.records[missing.ID] = missing
	if _, err := service.Summary(context.Background(), admin, missing.ID); !errors.Is(err, handoff.ErrSummaryNotFound) {
		t.Fatalf("missing summary err = %v", err)
	}
}

func TestRegenerateReturnsToSummarizingAndKeepsOldMetadata(t *testing.T) {
	service, repo := newServiceWithCAS(t, newFakeSummaryCAS())
	record := deviceRecord(handoff.StatusSummaryReady)
	record.Attempt = 1
	record.SummarySHA256 = strings.Repeat("a", 64)
	record.SummaryBytes = 100
	record.SkillVersion = strings.Repeat("b", 64)
	record.RedactionRuleVersion = "redact-v1"
	repo.records[record.ID] = record

	if _, err := service.Regenerate(context.Background(), handoff.Caller{Principal: "user"}, record.ID); !errors.Is(err, handoff.ErrForbidden) {
		t.Fatalf("non-admin err = %v", err)
	}
	got, err := service.Regenerate(context.Background(), admin, record.ID)
	if err != nil {
		t.Fatalf("regenerate: %v", err)
	}
	if got.Status != handoff.StatusSummarizing || got.Attempt != 2 ||
		got.SummarySHA256 != record.SummarySHA256 {
		t.Fatalf("record = %+v", got)
	}
	if len(repo.events) != 1 || repo.events[0].Action != handoff.EventRegenerated ||
		repo.events[0].FromStatus != handoff.StatusSummaryReady ||
		repo.events[0].ToStatus != handoff.StatusSummarizing {
		t.Fatalf("events = %+v", repo.events)
	}

	repeat, err := service.Regenerate(context.Background(), admin, record.ID)
	if err != nil {
		t.Fatalf("repeat: %v", err)
	}
	if repeat.Attempt != 2 || len(repo.events) != 1 {
		t.Fatalf("repeat = %+v (%d events)", repeat, len(repo.events))
	}

	notReady := deviceRecord(handoff.StatusRequested)
	repo.records[notReady.ID] = notReady
	if _, err := service.Regenerate(context.Background(), admin, notReady.ID); !errors.Is(err, handoff.ErrInvalidTransition) {
		t.Fatalf("wrong status err = %v", err)
	}
}

func TestGetAndListBySource(t *testing.T) {
	service, _, _ := newService(t)
	record, err := service.Create(context.Background(), admin, validRequest())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := service.Get(context.Background(), record.ID)
	if err != nil || got.ID != record.ID {
		t.Fatalf("get = %+v, %v", got, err)
	}
	if _, err := service.Get(context.Background(), "missing"); !errors.Is(err, handoff.ErrNotFound) {
		t.Fatalf("missing = %v", err)
	}
	list, err := service.BySource(context.Background(), "lin-source")
	if err != nil || len(list) != 1 || list[0].ID != record.ID {
		t.Fatalf("list = %+v, %v", list, err)
	}
	empty, err := service.BySource(context.Background(), "other")
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty list = %+v, %v", empty, err)
	}
}

func TestCreateRejectsUnsupportedSourceAgentAndSameDirection(t *testing.T) {
	service, _, sources := newService(t)
	sources.sources["lin-source"] = handoff.Source{LineageID: "lin-source", Agent: "mystery", DeviceID: "dev-source"}
	if _, err := service.Create(context.Background(), admin, validRequest()); !errors.Is(err, handoff.ErrInvalidRequest) {
		t.Fatalf("unknown source err = %v", err)
	}

	sources.sources["lin-source"] = handoff.Source{LineageID: "lin-source", Agent: "codex", DeviceID: "dev-source"}
	if _, err := service.Create(context.Background(), admin, validRequest()); !errors.Is(err, handoff.ErrInvalidRequest) {
		t.Fatalf("source == target err = %v", err)
	}
}

func TestCreateSupportsCodexToClaude(t *testing.T) {
	service, repo, sources := newService(t)
	sources.sources["lin-source"] = handoff.Source{LineageID: "lin-source", Agent: "codex", DeviceID: "dev-source"}
	request := validRequest()
	request.TargetAgent = "claude"
	record, err := service.Create(context.Background(), admin, request)
	if err != nil {
		t.Fatalf("codex to claude: %v", err)
	}
	if record.SourceAgent != "codex" || record.TargetAgent != "claude" {
		t.Fatalf("record = %+v", record)
	}
	if len(repo.records) != 1 {
		t.Fatalf("records = %d", len(repo.records))
	}
}
