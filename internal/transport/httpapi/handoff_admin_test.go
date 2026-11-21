package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"agentrepo/internal/auth"
	"agentrepo/internal/devices"
	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffhub"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/sessions/redact"
	"agentrepo/internal/storage/contentfs"
	"agentrepo/internal/storage/sqlite"
)

type handoffTestAgents struct{}

func (handoffTestAgents) Supported(agent string) bool {
	return agent == "claude" || agent == "codex"
}

func (handoffTestAgents) Display(agent string) string {
	switch agent {
	case "claude":
		return "Claude"
	case "codex":
		return "Codex"
	default:
		return agent
	}
}

type handoffTestRedactor struct{}

func (handoffTestRedactor) Text(value string) string { return redact.Text(value) }

func (handoffTestRedactor) RuleVersion() string { return redact.RuleVersion }

type handoffTestSources struct {
	sources map[string]handoff.Source
}

type handoffTestTargets struct {
	store *sqlite.Store
}

func (f handoffTestTargets) CreateHandoffTarget(ctx context.Context, _ handoff.Caller, source, target, targetAgent, head string) error {
	// The handoffs table has a foreign key to protocol_lineages, so the fake
	// creator must produce the row the real lineage service would create.
	return f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		if _, err := tx.State(target); err == nil {
			return nil
		}
		return tx.PutState(lineage.State{
			ID: target, RepoKey: "git:example/repo", Title: "目标会话", Agent: targetAgent,
			HistoryHead: lineage.EmptyHead(), Runs: map[string]lineage.Run{},
			Checkpoints: map[string]lineage.Checkpoint{}, IssuedClaims: map[string]lineage.Claim{},
			Parent: &lineage.Parent{Kind: lineage.ParentKindHandoff, LineageID: source, Head: lineage.Head{Hash: head}},
		})
	})
}

func (f handoffTestTargets) DiscardHandoffTarget(ctx context.Context, _ handoff.Caller, _, target, _ string) error {
	return f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		if _, err := tx.State(target); err != nil {
			return nil
		}
		return tx.DeleteState(target)
	})
}

type handoffTestBinder struct{}

func (handoffTestBinder) BindHandoffTarget(context.Context, handoffhub.TargetBinding) (string, error) {
	return "copy-target", nil
}

func (f *handoffTestSources) HandoffSource(_ context.Context, _ handoff.Caller, id string) (handoff.Source, error) {
	source, ok := f.sources[id]
	if !ok {
		return handoff.Source{}, handoff.ErrSourceNotBound
	}
	return source, nil
}

func newHandoffServer(t *testing.T) (*Server, *sqlite.Store) {
	t.Helper()
	dataDir := t.TempDir()
	path := filepath.Join(dataDir, "hub", "agentrepo.db")
	store, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// handoffs.source_lineage_id is a foreign key. Seed the two source rows the
	// fake resolver reports, then close this auxiliary connection.
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO protocol_lineages(lineage_id,state_json) VALUES('lin-source','{}'),('lin-other','{}')`); err != nil {
		_ = raw.Close()
		t.Fatalf("seed lineages: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	sources := &handoffTestSources{sources: map[string]handoff.Source{
		"lin-source": {LineageID: "lin-source", Title: "源会话", Agent: "claude", DeviceID: "dev-source"},
		"lin-other":  {LineageID: "lin-other", Title: "另一会话", Agent: "claude", DeviceID: "dev-source"},
	}}
	summaries := contentfs.NewSummaryStore(dataDir)
	service := handoffhub.New(store, sources, handoffhub.Options{
		Summaries: summaries,
		Targets:   handoffTestTargets{store: store},
		Redactor:  handoffTestRedactor{},
		Agents:    handoffTestAgents{},
	})
	srv := &Server{
		Auth:     auth.NewAuthenticator(store, "admin-pass"),
		Devices:  devices.NewDevices(store, nil),
		Handoffs: service,
		HandoffDevices: handoffhub.NewDevice(store, handoffhub.Options{
			Summaries: summaries,
			Binder:    handoffTestBinder{},
			Redactor:  handoffTestRedactor{},
		}),
		AllowedHosts: Hosts("7433"),
	}
	t.Cleanup(func() {
		srv.BeginShutdown()
		srv.WaitRunners()
		srv.WaitHandlers()
		_ = store.Close()
	})
	return srv, store
}

func handoffCreateBody(source, device, cwd, agent, requestID string) map[string]any {
	body := map[string]any{
		"sourceLineageId": source,
		"targetDeviceId":  device,
		"targetCwd":       cwd,
		"targetAgent":     agent,
	}
	if requestID != "" {
		body["requestId"] = requestID
	}
	return body
}

func decodeHandoff(t *testing.T, body []byte) handoff.Record {
	t.Helper()
	var record handoff.Record
	if err := json.Unmarshal(body, &record); err != nil {
		t.Fatalf("decode handoff: %v (%s)", err, body)
	}
	return record
}

func nonAdminBearer(t *testing.T, srv *Server, cookie string) string {
	t.Helper()
	issued := hubCall(t, srv, http.MethodPost, "/api/auth/tokens", "",
		mustJSON(t, map[string]any{"label": "handoff-user", "allowedRepos": []string{"*"}, "confirmAllRepos": true}),
		"http://127.0.0.1:7433", headerCookie(cookie))
	if issued.Code != http.StatusOK {
		t.Fatalf("issue token = %d %s", issued.Code, issued.Body.String())
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(issued.Body.Bytes(), &body); err != nil || body.Token == "" {
		t.Fatalf("token body = %s (%v)", issued.Body.String(), err)
	}
	return body.Token
}

func TestHandoffAdminRejectsNonAdmin(t *testing.T) {
	srv, _ := newHandoffServer(t)
	cookie := loginAdmin(t, srv)
	bearer := nonAdminBearer(t, srv, cookie)

	calls := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/hub/handoffs", mustJSON(t, handoffCreateBody("lin-source", "dev-target", "/work/repo", "codex", "req-1"))},
		{http.MethodGet, "/api/hub/handoffs?sourceLineageId=lin-source", ""},
		{http.MethodGet, "/api/hub/handoffs/missing", ""},
		{http.MethodPost, "/api/hub/handoffs/missing", `{"action":"cancel"}`},
	}
	for _, call := range calls {
		res := hubCall(t, srv, call.method, call.path, bearer, call.body, "", nil)
		if res.Code != http.StatusForbidden {
			t.Fatalf("%s %s = %d %s", call.method, call.path, res.Code, res.Body.String())
		}
	}
}

func TestHandoffCreateGetListAndAudit(t *testing.T) {
	srv, store := newHandoffServer(t)
	cookie := loginAdmin(t, srv)

	created := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs", "",
		mustJSON(t, handoffCreateBody("lin-source", "dev-target", "/work/repo", "codex", "req-1")),
		"http://127.0.0.1:7433", headerCookie(cookie))
	if created.Code != http.StatusOK {
		t.Fatalf("create = %d %s", created.Code, created.Body.String())
	}
	record := decodeHandoff(t, created.Body.Bytes())
	if record.ID == "" || record.Status != handoff.StatusRequested ||
		record.SourceAgent != "claude" || record.TargetDeviceID != "dev-target" {
		t.Fatalf("record = %+v", record)
	}

	got := hubCall(t, srv, http.MethodGet, "/api/hub/handoffs/"+record.ID, "", "", "", headerCookie(cookie))
	if got.Code != http.StatusOK {
		t.Fatalf("get = %d %s", got.Code, got.Body.String())
	}
	if decodeHandoff(t, got.Body.Bytes()).ID != record.ID {
		t.Fatalf("get body = %s", got.Body.String())
	}

	listed := hubCall(t, srv, http.MethodGet, "/api/hub/handoffs?sourceLineageId=lin-source", "", "", "", headerCookie(cookie))
	if listed.Code != http.StatusOK {
		t.Fatalf("list = %d %s", listed.Code, listed.Body.String())
	}
	var records []handoff.Record
	if err := json.Unmarshal(listed.Body.Bytes(), &records); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(records) != 1 || records[0].ID != record.ID {
		t.Fatalf("list = %+v", records)
	}

	events, err := store.HandoffEvents(context.Background(), record.ID)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if len(events) != 1 || events[0].Action != handoff.EventCreated ||
		events[0].ActorID == "" || events[0].ToStatus != handoff.StatusRequested {
		t.Fatalf("events = %+v", events)
	}
}

func TestHandoffCreateRejectsUnboundSource(t *testing.T) {
	srv, store := newHandoffServer(t)
	cookie := loginAdmin(t, srv)
	res := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs", "",
		mustJSON(t, handoffCreateBody("missing", "dev-target", "/work/repo", "codex", "req-1")),
		"http://127.0.0.1:7433", headerCookie(cookie))
	if res.Code != http.StatusConflict {
		t.Fatalf("create = %d %s", res.Code, res.Body.String())
	}
	if records, err := store.HandoffsBySource(context.Background(), "missing"); err != nil || len(records) != 0 {
		t.Fatalf("unbound source records = %+v, %v", records, err)
	}
}

func TestHandoffCreateValidatesInput(t *testing.T) {
	srv, _ := newHandoffServer(t)
	cookie := loginAdmin(t, srv)
	for name, body := range map[string]map[string]any{
		"relative cwd":   handoffCreateBody("lin-source", "dev-target", "work/repo", "codex", "req-1"),
		"unknown agent":  handoffCreateBody("lin-source", "dev-target", "/work/repo", "mystery", "req-1"),
		"missing device": handoffCreateBody("lin-source", "", "/work/repo", "codex", "req-1"),
	} {
		t.Run(name, func(t *testing.T) {
			res := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs", "",
				mustJSON(t, body), "http://127.0.0.1:7433", headerCookie(cookie))
			if res.Code != http.StatusBadRequest {
				t.Fatalf("status = %d %s", res.Code, res.Body.String())
			}
		})
	}
}

func TestHandoffCreateRejectsSecondActiveTarget(t *testing.T) {
	srv, _ := newHandoffServer(t)
	cookie := loginAdmin(t, srv)
	first := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs", "",
		mustJSON(t, handoffCreateBody("lin-source", "dev-target", "/work/repo", "codex", "req-1")),
		"http://127.0.0.1:7433", headerCookie(cookie))
	if first.Code != http.StatusOK {
		t.Fatalf("first = %d %s", first.Code, first.Body.String())
	}
	second := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs", "",
		mustJSON(t, handoffCreateBody("lin-source", "dev-other", "/work/repo", "codex", "req-2")),
		"http://127.0.0.1:7433", headerCookie(cookie))
	if second.Code != http.StatusConflict {
		t.Fatalf("second = %d %s", second.Code, second.Body.String())
	}
}

func TestHandoffCreateIsIdempotentForRepeatedRequest(t *testing.T) {
	srv, store := newHandoffServer(t)
	cookie := loginAdmin(t, srv)
	body := mustJSON(t, handoffCreateBody("lin-source", "dev-target", "/work/repo", "codex", "req-1"))
	var ids []string
	for i := 0; i < 2; i++ {
		res := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs", "", body, "http://127.0.0.1:7433", headerCookie(cookie))
		if res.Code != http.StatusOK {
			t.Fatalf("create %d = %d %s", i, res.Code, res.Body.String())
		}
		ids = append(ids, decodeHandoff(t, res.Body.Bytes()).ID)
	}
	if ids[0] != ids[1] {
		t.Fatalf("ids = %v", ids)
	}
	records, err := store.HandoffsBySource(context.Background(), "lin-source")
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %+v, %v", records, err)
	}
	events, err := store.HandoffEvents(context.Background(), ids[0])
	if err != nil || len(events) != 1 {
		t.Fatalf("events = %+v, %v", events, err)
	}
}

func TestHandoffCancelIsIdempotentAndAudited(t *testing.T) {
	srv, store := newHandoffServer(t)
	cookie := loginAdmin(t, srv)
	created := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs", "",
		mustJSON(t, handoffCreateBody("lin-source", "dev-target", "/work/repo", "codex", "req-1")),
		"http://127.0.0.1:7433", headerCookie(cookie))
	record := decodeHandoff(t, created.Body.Bytes())

	for i := 0; i < 2; i++ {
		res := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs/"+record.ID, "",
			`{"action":"cancel"}`, "http://127.0.0.1:7433", headerCookie(cookie))
		if res.Code != http.StatusOK {
			t.Fatalf("cancel %d = %d %s", i, res.Code, res.Body.String())
		}
		if got := decodeHandoff(t, res.Body.Bytes()); got.Status != handoff.StatusCancelled {
			t.Fatalf("cancel %d status = %q", i, got.Status)
		}
	}
	events, err := store.HandoffEvents(context.Background(), record.ID)
	if err != nil || len(events) != 2 {
		t.Fatalf("events = %+v, %v", events, err)
	}
	// Events created in the same clock tick have no stable relative order; find
	// the cancel event by action instead of assuming an index.
	var cancelled *handoff.Event
	for i := range events {
		if events[i].Action == handoff.EventCancelled {
			cancelled = &events[i]
		}
	}
	if cancelled == nil || cancelled.FromStatus != handoff.StatusRequested ||
		cancelled.ToStatus != handoff.StatusCancelled || cancelled.ActorID == "" {
		t.Fatalf("cancel event = %+v", events)
	}
}

func TestHandoffCancelRejectedFromTargetCreating(t *testing.T) {
	srv, store := newHandoffServer(t)
	cookie := loginAdmin(t, srv)
	created := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs", "",
		mustJSON(t, handoffCreateBody("lin-source", "dev-target", "/work/repo", "codex", "req-1")),
		"http://127.0.0.1:7433", headerCookie(cookie))
	record := decodeHandoff(t, created.Body.Bytes())

	record.Status = handoff.StatusTargetCreating
	if err := store.UpdateHandoff(context.Background(), record); err != nil {
		t.Fatalf("advance: %v", err)
	}
	res := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs/"+record.ID, "",
		`{"action":"cancel"}`, "http://127.0.0.1:7433", headerCookie(cookie))
	if res.Code != http.StatusConflict {
		t.Fatalf("cancel = %d %s", res.Code, res.Body.String())
	}
	events, err := store.HandoffEvents(context.Background(), record.ID)
	if err != nil || len(events) != 1 {
		t.Fatalf("rejected cancel events = %+v, %v", events, err)
	}
}

func TestHandoffUnknownActionAndMissingRecord(t *testing.T) {
	srv, _ := newHandoffServer(t)
	cookie := loginAdmin(t, srv)
	missing := hubCall(t, srv, http.MethodGet, "/api/hub/handoffs/nope", "", "", "", headerCookie(cookie))
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing get = %d %s", missing.Code, missing.Body.String())
	}
	unsupported := hubCall(t, srv, http.MethodPost, "/api/hub/handoffs/nope", "",
		`{"action":"bogus"}`, "http://127.0.0.1:7433", headerCookie(cookie))
	if unsupported.Code != http.StatusNotImplemented {
		t.Fatalf("unsupported action = %d %s", unsupported.Code, unsupported.Body.String())
	}
}
