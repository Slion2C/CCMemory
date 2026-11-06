package httpapi

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/sessions/lineage"
)

var recoveryTestNow = time.Date(2026, 11, 6, 9, 0, 0, 0, time.UTC)

const (
	recoveryTestOrigin = "http://127.0.0.1:7433"
	recoveryRepo       = "git:host/org/repo"
	recoveryTaskID     = "verify-task-a"
)

// recoveryRoutes lists every recovery route with one representative path. Each path is used with a
// minimal body only to prove the route answers.
var recoveryRoutes = []struct{ method, path string }{
	{http.MethodGet, "/api/hub/protocol/recovery/keys"},
	{http.MethodPost, "/api/hub/protocol/recovery/keys"},
	{http.MethodPost, "/api/hub/protocol/recovery/keys/key-a/revoke"},
	{http.MethodGet, "/api/hub/protocol/recovery/profiles"},
	{http.MethodPost, "/api/hub/protocol/recovery/profiles"},
	{http.MethodPost, "/api/hub/protocol/recovery/profiles/profile-a/v1/revoke"},
	{http.MethodPost, "/api/hub/protocol/recovery/acceptances/acc-a/revoke"},
	{http.MethodPost, "/api/hub/protocol/recovery/challenges"},
	{http.MethodPost, "/api/hub/protocol/recovery/tasks/" + recoveryTaskID + "/attestation"},
	{http.MethodGet, "/api/hub/protocol/recovery/tasks?lineageId=x0"},
	{http.MethodGet, "/api/hub/protocol/recovery/tasks/" + recoveryTaskID},
}

// newRecoveryServer returns an authenticated hub server with a real SQLite store and a recovery
// service. The service is enabled only when the test asks for it.
func newRecoveryServer(t *testing.T, enabled bool) (*Server, lineage.Store, func()) {
	t.Helper()
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	srv.Protocol = lineage.New(st, lineage.Options{})
	srv.Recovery = lineage.NewRecoveryService(st, lineage.RecoveryOptions{
		Enabled: enabled,
		Now:     func() time.Time { return recoveryTestNow },
		VerifyPackage: func(context.Context, lineage.State, lineage.Copy, lineage.Checkpoint) (lineage.RecoveryPackage, error) {
			return lineage.RecoveryPackage{}, nil
		},
	})
	return srv, st, cleanup
}

// rawCall sends one request through the whole handler chain. mutate may change the request after
// the defaults are set.
func rawCall(t *testing.T, srv *Server, method, path string, body io.Reader, mutate func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, body)
	req.Host = "127.0.0.1:7433"
	if method != http.MethodGet && method != http.MethodHead {
		req.Header.Set("Content-Type", "application/json")
	}
	if mutate != nil {
		mutate(req)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// asAdmin sets the administrator's session cookie and an allowed Origin, as the browser sends them.
func asAdmin(cookie string, mutate func(*http.Request)) func(*http.Request) {
	return func(r *http.Request) {
		r.Header.Set("Cookie", sessionCookie+"="+cookie)
		r.Header.Set("Origin", recoveryTestOrigin)
		if mutate != nil {
			mutate(r)
		}
	}
}

// asDevice sends a runner device bearer token. Bearer requests carry no Origin.
func asDevice(token string) func(*http.Request) {
	return func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+token)
	}
}

func adminCall(t *testing.T, srv *Server, cookie, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return rawCall(t, srv, method, path, strings.NewReader(body), asAdmin(cookie, nil))
}

func deviceCall(t *testing.T, srv *Server, token, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return rawCall(t, srv, method, path, strings.NewReader(body), asDevice(token))
}

// recoveryErrorCode returns the fixed code of an error response. It fails on any other body shape.
func recoveryErrorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var out struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("error body is not a JSON error object: %v: %s", err, rec.Body.String())
	}
	return out.Error
}

func newRecoveryPublicKey(t *testing.T) ed25519.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

func recoveryKeyJSON(t *testing.T, id string, pub ed25519.PublicKey) string {
	t.Helper()
	return mustJSON(t, map[string]any{
		"id":              id,
		"verifierId":      "verifier-a",
		"publicKey":       pub,
		"repoKeys":        []string{recoveryRepo},
		"targetDeviceIds": []string{"recovery-a"},
	})
}

func recoveryProfileJSON(t *testing.T, id, version string) string {
	t.Helper()
	return mustJSON(t, map[string]any{
		"id":                    id,
		"version":               version,
		"rulesVersion":          "rules-1",
		"agent":                 "codex",
		"agentVersion":          "1.0.0",
		"agentBinarySha256":     strings.Repeat("a", 64),
		"targetOs":              "windows",
		"sessionScope":          "single-session",
		"sourceAdapterVersions": []string{"codex-adapter-1"},
		"enabled":               true,
	})
}

// recoveryChallengeJSON builds a complete challenge request. prefix is an optional field list that
// ends with a comma, and ttl is the raw JSON value of ttlSeconds.
func recoveryChallengeJSON(prefix, ttl string) string {
	return fmt.Sprintf(`{%s"lineageId":"x0","checkpointId":"cp-a","keyId":"key-a","profileId":"profile-a","profileVersion":"v1",`+
		`"target":{"runtime":{"deviceId":"recovery-a","runtimeId":"runtime-recovery-a","generation":1,"machineId":"machine-recovery-a"},`+
		`"copy":{"copyId":"copy-a","deviceId":"recovery-a","homeId":"home-a","fileInstanceId":"file-a","nativeKey":"native-a","lineageId":"x0"},"os":"windows"},`+
		`"targetCut":{"offset":0,"recordCount":0,"chainHash":%q,"adapterVersion":"codex-adapter-1"},"ttlSeconds":%s}`,
		prefix, lineage.EmptyHead().Hash, ttl)
}

// recoveryAttestationStub is a structurally valid attestation with an unchecked signature. It is
// used only where the request must fail before the signature is verified.
func recoveryAttestationStub(taskID string) string {
	return fmt.Sprintf(`{"report":{"version":%q,"verifierId":"verifier-a","challenge":{"taskId":%q},"outcome":"passed"},"signature":"AAAA"}`,
		lineage.AttestationVersion, taskID)
}

// recoveryAction sends one protocol action and decodes its result.
func recoveryAction(t *testing.T, srv *Server, token string, q lineage.Request) lineage.Result {
	t.Helper()
	rec := hubCall(t, srv, http.MethodPost, "/api/hub/protocol/actions", token, mustJSON(t, q), "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s = %d %s", q.Action, rec.Code, rec.Body.String())
	}
	var out lineage.Result
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// createRecoveryLineage registers the device runtime and creates one lineage in repoKey. It returns
// the runtime the device registered.
func createRecoveryLineage(t *testing.T, srv *Server, token, deviceID, repoKey, lineageID string) lineage.Runtime {
	t.Helper()
	registered := recoveryAction(t, srv, token, lineage.Request{
		Version:   lineage.Version,
		Action:    "runtime.register",
		RequestID: "register-" + deviceID,
		Runtime:   lineage.Runtime{DeviceID: deviceID, ID: "runtime-" + deviceID, MachineID: "machine-" + deviceID},
	})
	if registered.Runtime == nil {
		t.Fatal("runtime.register returned no runtime")
	}
	runtime := *registered.Runtime
	recoveryAction(t, srv, token, lineage.Request{
		Version:   lineage.Version,
		Action:    "lineage.create",
		RequestID: "create-" + lineageID,
		Runtime:   runtime,
		LineageID: lineageID,
		RepoKey:   repoKey,
		Copy:      lineage.Copy{ID: "copy-a"},
	})
	return runtime
}

func decodeRecoveryTask(t *testing.T, rec *httptest.ResponseRecorder) lineage.RecoveryTask {
	t.Helper()
	var task lineage.RecoveryTask
	if err := json.Unmarshal(rec.Body.Bytes(), &task); err != nil {
		t.Fatalf("task body: %v: %s", err, rec.Body.String())
	}
	return task
}

func decodeRecoveryTaskList(t *testing.T, rec *httptest.ResponseRecorder) []lineage.RecoveryTask {
	t.Helper()
	var out struct {
		Tasks []lineage.RecoveryTask `json:"tasks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("task list body: %v: %s", err, rec.Body.String())
	}
	return out.Tasks
}

// recoveryFixture is one enabled service with a trusted verifier, an enabled profile, a lineage
// with a code checkpoint, and one issued task bound to that checkpoint. The task is written through
// the storage transaction. The core issue path also needs verified CAS ownership, which these
// routing and read tests do not model.
type recoveryFixture struct {
	srv         *Server
	cookie      string
	owner       string // device recovery-a: the target device of the task, with the repo grant
	sameRepo    string // device recovery-c: the repo grant, but not the target device
	foreign     string // device recovery-b: another repository only
	verifierKey ed25519.PrivateKey
	task        lineage.RecoveryTask
	cleanup     func()
}

func newRecoveryFixture(t *testing.T) *recoveryFixture {
	t.Helper()
	srv, st, cleanup := newRecoveryServer(t, true)
	fx := &recoveryFixture{srv: srv, cleanup: cleanup}
	fx.cookie = loginAdmin(t, srv)

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	fx.verifierKey = priv
	if rec := adminCall(t, srv, fx.cookie, http.MethodPost, "/api/hub/protocol/recovery/keys", recoveryKeyJSON(t, "key-a", pub)); rec.Code != http.StatusOK {
		t.Fatalf("register key = %d %s", rec.Code, rec.Body.String())
	}
	if rec := adminCall(t, srv, fx.cookie, http.MethodPost, "/api/hub/protocol/recovery/profiles", recoveryProfileJSON(t, "profile-a", "v1")); rec.Code != http.StatusOK {
		t.Fatalf("register profile = %d %s", rec.Code, rec.Body.String())
	}
	fx.owner = pairBlobDevice(t, srv, "recovery-a", []string{recoveryRepo})
	fx.sameRepo = pairBlobDevice(t, srv, "recovery-c", []string{recoveryRepo})
	fx.foreign = pairBlobDevice(t, srv, "recovery-b", []string{"git:host/other"})
	runtime := createRecoveryLineage(t, srv, fx.owner, "recovery-a", recoveryRepo, "x0")

	head := lineage.EmptyHead()
	cut := lineage.NativeCut{Offset: 0, Records: 0, Hash: head.Hash, AdapterVersion: "codex-adapter-1"}
	code := lineage.CodeBinding{
		SnapshotSHA:    strings.Repeat("a", 40),
		TreeSHA:        strings.Repeat("b", 40),
		ManifestSHA256: strings.Repeat("c", 64),
		BundleSHA256:   strings.Repeat("d", 64),
		AdapterVersion: "code-adapter-1",
		ExcludeRules:   "rules-1",
		CheckpointID:   "cp-a",
	}
	cp := lineage.Checkpoint{ID: "cp-a", NativeCut: cut, CoversThrough: head, Manifest: strings.Repeat("e", 64), Code: &code}
	challenge := lineage.RecoveryChallenge{
		TaskID:       recoveryTaskID,
		Nonce:        []byte("0123456789abcdef0123456789abcdef"),
		IssuedAt:     recoveryTestNow,
		ExpiresAt:    recoveryTestNow.Add(15 * time.Minute),
		RulesVersion: "rules-1",
		UserMarker:   "CCMEMORY_VERIFY_fixture",
		Binding: lineage.RecoveryBinding{
			LineageID:         "x0",
			CheckpointID:      "cp-a",
			ManifestSHA256:    cp.Manifest,
			NativeCut:         cut,
			CoversThrough:     head,
			Code:              &code,
			OriginalSessionID: "native-session-a",
			Target: lineage.TargetRuntime{
				Runtime: runtime,
				Copy:    lineage.Copy{ID: "copy-a", DeviceID: "recovery-a", LineageID: "x0", HomeID: "home-a", FileInstanceID: "file-a", NativeKey: "native-a"},
				OS:      "windows",
			},
			Agent:     lineage.AgentIdentity{Name: "codex", Version: "1.0.0", BinarySHA256: strings.Repeat("a", 64)},
			TargetCut: cut,
		},
	}
	fx.task = lineage.RecoveryTask{
		ID:             recoveryTaskID,
		LineageID:      "x0",
		CheckpointID:   "cp-a",
		VerifierID:     "verifier-a",
		KeyID:          "key-a",
		ProfileID:      "profile-a",
		ProfileVersion: "v1",
		Challenge:      challenge,
		State:          lineage.RecoveryTaskIssued,
		CreatedAt:      recoveryTestNow,
	}
	err = st.ProtocolTransaction(context.Background(), func(tx lineage.Transaction) error {
		state, err := tx.State("x0")
		if err != nil {
			return err
		}
		state.Checkpoints = map[string]lineage.Checkpoint{"cp-a": cp}
		if err := tx.PutState(state); err != nil {
			return err
		}
		rtx, ok := tx.(lineage.RecoveryTransaction)
		if !ok {
			return errors.New("store transaction has no recovery extension")
		}
		return rtx.PutRecoveryTask(fx.task)
	})
	if err != nil {
		t.Fatal(err)
	}
	return fx
}

func TestRecoveryRoutesAnswer404WithoutService(t *testing.T) {
	srv, _, cleanup := newRecoveryServer(t, true)
	defer cleanup()
	srv.Recovery = nil
	cookie := loginAdmin(t, srv)
	for _, route := range recoveryRoutes {
		rec := adminCall(t, srv, cookie, route.method, route.path, "{}")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s %s without a service = %d %s", route.method, route.path, rec.Code, rec.Body.String())
		}
	}
}

func TestRecoveryRoutesRequireAuthentication(t *testing.T) {
	srv, _, cleanup := newRecoveryServer(t, true)
	defer cleanup()
	for _, route := range recoveryRoutes {
		rec := rawCall(t, srv, route.method, route.path, strings.NewReader("{}"), nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without login = %d %s", route.method, route.path, rec.Code, rec.Body.String())
		}
	}
}

func TestRecoveryAdminManagesKeysAndProfiles(t *testing.T) {
	srv, _, cleanup := newRecoveryServer(t, true)
	defer cleanup()
	cookie := loginAdmin(t, srv)
	pub := newRecoveryPublicKey(t)

	if rec := adminCall(t, srv, cookie, http.MethodPost, "/api/hub/protocol/recovery/keys", recoveryKeyJSON(t, "key-a", pub)); rec.Code != http.StatusOK || !jsonContains(rec.Body.String(), "key-a") {
		t.Fatalf("register key = %d %s", rec.Code, rec.Body.String())
	}
	if rec := adminCall(t, srv, cookie, http.MethodGet, "/api/hub/protocol/recovery/keys", ""); rec.Code != http.StatusOK || !jsonContains(rec.Body.String(), "key-a") || strings.Contains(rec.Body.String(), "revokedAt") {
		t.Fatalf("list keys = %d %s", rec.Code, rec.Body.String())
	}
	if rec := adminCall(t, srv, cookie, http.MethodPost, "/api/hub/protocol/recovery/profiles", recoveryProfileJSON(t, "profile-a", "v1")); rec.Code != http.StatusOK {
		t.Fatalf("register profile = %d %s", rec.Code, rec.Body.String())
	}
	if rec := adminCall(t, srv, cookie, http.MethodGet, "/api/hub/protocol/recovery/profiles", ""); rec.Code != http.StatusOK || !jsonContains(rec.Body.String(), "profile-a") {
		t.Fatalf("list profiles = %d %s", rec.Code, rec.Body.String())
	}

	if rec := adminCall(t, srv, cookie, http.MethodPost, "/api/hub/protocol/recovery/keys/key-a/revoke", `{"reason":"rotated"}`); rec.Code != http.StatusOK {
		t.Fatalf("revoke key = %d %s", rec.Code, rec.Body.String())
	}
	if rec := adminCall(t, srv, cookie, http.MethodPost, "/api/hub/protocol/recovery/keys/key-a/revoke", `{"reason":"rotated"}`); rec.Code != http.StatusOK {
		t.Fatalf("repeat revoke key = %d %s", rec.Code, rec.Body.String())
	}
	if rec := adminCall(t, srv, cookie, http.MethodGet, "/api/hub/protocol/recovery/keys", ""); !strings.Contains(rec.Body.String(), "revokedAt") {
		t.Fatalf("revoked key not listed as revoked: %s", rec.Body.String())
	}
	if rec := adminCall(t, srv, cookie, http.MethodPost, "/api/hub/protocol/recovery/profiles/profile-a/v1/revoke", `{"reason":"retired"}`); rec.Code != http.StatusOK {
		t.Fatalf("revoke profile = %d %s", rec.Code, rec.Body.String())
	}
	if rec := adminCall(t, srv, cookie, http.MethodGet, "/api/hub/protocol/recovery/profiles", ""); !strings.Contains(rec.Body.String(), "revokedAt") {
		t.Fatalf("revoked profile not listed as revoked: %s", rec.Body.String())
	}

	missing := []struct{ path, body string }{
		{"/api/hub/protocol/recovery/acceptances/acc-missing/revoke", `{"reason":"audit"}`},
		{"/api/hub/protocol/recovery/keys/key-missing/revoke", `{"reason":"audit"}`},
	}
	for _, tc := range missing {
		rec := adminCall(t, srv, cookie, http.MethodPost, tc.path, tc.body)
		if rec.Code != http.StatusNotFound || recoveryErrorCode(t, rec) != "recovery_not_found" {
			t.Fatalf("%s = %d %s", tc.path, rec.Code, rec.Body.String())
		}
	}
	if rec := adminCall(t, srv, cookie, http.MethodPost, "/api/hub/protocol/recovery/keys/key-a/revoke", `{"reason":" "}`); rec.Code != http.StatusBadRequest || recoveryErrorCode(t, rec) != "recovery_invalid" {
		t.Fatalf("blank reason = %d %s", rec.Code, rec.Body.String())
	}
}

func TestRecoveryKeyAndProfileAdminIsEnforcedForDevices(t *testing.T) {
	srv, _, cleanup := newRecoveryServer(t, true)
	defer cleanup()
	cookie := loginAdmin(t, srv)
	device := pairBlobDevice(t, srv, "recovery-a", []string{recoveryRepo})
	pub := newRecoveryPublicKey(t)

	cases := []struct{ name, method, path, body string }{
		{"list keys", http.MethodGet, "/api/hub/protocol/recovery/keys", ""},
		{"register key", http.MethodPost, "/api/hub/protocol/recovery/keys", recoveryKeyJSON(t, "key-x", pub)},
		{"revoke key", http.MethodPost, "/api/hub/protocol/recovery/keys/key-x/revoke", `{"reason":"x"}`},
		{"list profiles", http.MethodGet, "/api/hub/protocol/recovery/profiles", ""},
		{"register profile", http.MethodPost, "/api/hub/protocol/recovery/profiles", recoveryProfileJSON(t, "profile-x", "v1")},
		{"revoke profile", http.MethodPost, "/api/hub/protocol/recovery/profiles/profile-x/v1/revoke", `{"reason":"x"}`},
		{"revoke acceptance", http.MethodPost, "/api/hub/protocol/recovery/acceptances/acc-x/revoke", `{"reason":"x"}`},
	}
	for _, tc := range cases {
		rec := deviceCall(t, srv, device, tc.method, tc.path, tc.body)
		if rec.Code != http.StatusForbidden || recoveryErrorCode(t, rec) != "recovery_forbidden" {
			t.Fatalf("device %s = %d %s", tc.name, rec.Code, rec.Body.String())
		}
	}
	keys := adminCall(t, srv, cookie, http.MethodGet, "/api/hub/protocol/recovery/keys", "")
	profiles := adminCall(t, srv, cookie, http.MethodGet, "/api/hub/protocol/recovery/profiles", "")
	if !strings.Contains(keys.Body.String(), `"keys":[]`) || !strings.Contains(profiles.Body.String(), `"profiles":[]`) {
		t.Fatalf("device request changed records: keys=%s profiles=%s", keys.Body.String(), profiles.Body.String())
	}
}

func TestRecoveryRejectsUnknownTrailingAndForgedFields(t *testing.T) {
	srv, _, cleanup := newRecoveryServer(t, true)
	defer cleanup()
	cookie := loginAdmin(t, srv)
	valid := recoveryKeyJSON(t, "key-s", newRecoveryPublicKey(t))
	profile := recoveryProfileJSON(t, "profile-s", "v1")
	const keysPath = "/api/hub/protocol/recovery/keys"
	const profilesPath = "/api/hub/protocol/recovery/profiles"
	const challengesPath = "/api/hub/protocol/recovery/challenges"
	const attestationPath = "/api/hub/protocol/recovery/tasks/" + recoveryTaskID + "/attestation"

	cases := []struct{ name, method, path, body string }{
		{"unknown top-level key field", http.MethodPost, keysPath, `{"id":"key-s","bogus":1}`},
		{"admin forgery in key body", http.MethodPost, keysPath, strings.Replace(valid, "{", `{"admin":true,`, 1)},
		{"server timestamp in key body", http.MethodPost, keysPath, strings.Replace(valid, "{", `{"createdAt":"2026-01-01T00:00:00Z",`, 1)},
		{"revoked flag at registration", http.MethodPost, keysPath, strings.Replace(valid, "{", `{"revokedAt":"2026-11-06T09:00:00Z",`, 1)},
		{"second JSON value after the key", http.MethodPost, keysPath, valid + " {}"},
		{"trailing garbage after the key", http.MethodPost, keysPath, valid + " x"},
		{"truncated key JSON", http.MethodPost, keysPath, `{"id":`},
		{"empty key body", http.MethodPost, keysPath, ""},
		{"server timestamp in profile body", http.MethodPost, profilesPath, strings.Replace(profile, "{", `{"createdAt":"2026-01-01T00:00:00Z",`, 1)},
		{"nested unknown field in target runtime", http.MethodPost, challengesPath, `{"target":{"runtime":{"deviceId":"recovery-a","bogus":1}}}`},
		{"nested unknown field in target cut", http.MethodPost, challengesPath, `{"targetCut":{"offset":0,"bogus":true}}`},
		{"client nonce in challenge", http.MethodPost, challengesPath, recoveryChallengeJSON(`"nonce":"AAAA",`, "0")},
		{"client user marker in challenge", http.MethodPost, challengesPath, recoveryChallengeJSON(`"userMarker":"m",`, "0")},
		{"admin caller object in challenge", http.MethodPost, challengesPath, recoveryChallengeJSON(`"caller":{"principal":"x","admin":true},`, "0")},
		{"negative ttl", http.MethodPost, challengesPath, recoveryChallengeJSON("", "-1")},
		{"ttl above one hour", http.MethodPost, challengesPath, recoveryChallengeJSON("", "3601")},
		{"ttl beyond int64", http.MethodPost, challengesPath, recoveryChallengeJSON("", "9223372036854775808")},
		{"ttl as string", http.MethodPost, challengesPath, recoveryChallengeJSON("", `"60"`)},
		{"proofAccepted in attestation", http.MethodPost, attestationPath, `{"proofAccepted":true}`},
		{"nested unknown field in attestation", http.MethodPost, attestationPath, `{"report":{"challenge":{"binding":{"bogus":1}}}}`},
		{"attestation for another task", http.MethodPost, attestationPath, recoveryAttestationStub("verify-task-b")},
		{"attestation without a task id", http.MethodPost, attestationPath, `{"report":{}}`},
	}
	for _, tc := range cases {
		rec := adminCall(t, srv, cookie, tc.method, tc.path, tc.body)
		if rec.Code != http.StatusBadRequest || recoveryErrorCode(t, rec) != "recovery_invalid" {
			t.Fatalf("%s = %d %s", tc.name, rec.Code, rec.Body.String())
		}
	}
	keys := adminCall(t, srv, cookie, http.MethodGet, keysPath, "")
	if !strings.Contains(keys.Body.String(), `"keys":[]`) {
		t.Fatalf("rejected request registered a key: %s", keys.Body.String())
	}
}

func TestRecoveryBodyLimitIsEnforcedBeforeDecoding(t *testing.T) {
	srv, _, cleanup := newRecoveryServer(t, true)
	defer cleanup()
	cookie := loginAdmin(t, srv)
	valid := recoveryKeyJSON(t, "key-l", newRecoveryPublicKey(t))
	const keysPath = "/api/hub/protocol/recovery/keys"

	atLimit := valid + strings.Repeat(" ", recoveryBodyLimit-len(valid))
	if rec := adminCall(t, srv, cookie, http.MethodPost, keysPath, atLimit); rec.Code != http.StatusOK {
		t.Fatalf("body of exactly %d bytes = %d %s", recoveryBodyLimit, rec.Code, rec.Body.String())
	}

	over := valid + strings.Repeat(" ", recoveryBodyLimit-len(valid)+1)
	if rec := adminCall(t, srv, cookie, http.MethodPost, keysPath, over); rec.Code != http.StatusRequestEntityTooLarge || recoveryErrorCode(t, rec) != "recovery_request_too_large" {
		t.Fatalf("body one byte over the limit = %d %s", rec.Code, rec.Body.String())
	}

	// Without a Content-Length the reader itself must stop the decoder.
	long := `{"id":"` + strings.Repeat("a", recoveryBodyLimit) + `"}`
	rec := rawCall(t, srv, http.MethodPost, keysPath, io.MultiReader(strings.NewReader(long)), asAdmin(cookie, nil))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("chunked oversize body = %d %s", rec.Code, rec.Body.String())
	}
}

func TestRecoveryKeepsHostOriginAndCSRFGuards(t *testing.T) {
	srv, _, cleanup := newRecoveryServer(t, true)
	defer cleanup()
	cookie := loginAdmin(t, srv)
	body := recoveryKeyJSON(t, "key-g", newRecoveryPublicKey(t))
	const keysPath = "/api/hub/protocol/recovery/keys"

	cases := []struct {
		name   string
		mutate func(*http.Request)
		status int
	}{
		{"foreign host", func(r *http.Request) { r.Host = "evil.example" }, http.StatusForbidden},
		{"cross-site fetch metadata", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }, http.StatusForbidden},
		{"foreign origin", func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }, http.StatusForbidden},
		{"cookie write without origin", func(r *http.Request) { r.Header.Del("Origin") }, http.StatusForbidden},
		{"non-JSON content type", func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }, http.StatusUnsupportedMediaType},
	}
	for _, tc := range cases {
		rec := rawCall(t, srv, http.MethodPost, keysPath, strings.NewReader(body), asAdmin(cookie, tc.mutate))
		if rec.Code != tc.status {
			t.Fatalf("%s = %d %s, want %d", tc.name, rec.Code, rec.Body.String(), tc.status)
		}
	}

	// A bearer token is not a cookie, so it is exempt from the Origin rule. The request then reaches
	// the handler, and the core refuses a non-administrator with the fixed code.
	device := pairBlobDevice(t, srv, "recovery-a", []string{recoveryRepo})
	rec := rawCall(t, srv, http.MethodPost, keysPath, strings.NewReader(body), asDevice(device))
	if rec.Code != http.StatusForbidden || recoveryErrorCode(t, rec) != "recovery_forbidden" {
		t.Fatalf("bearer write without origin = %d %s", rec.Code, rec.Body.String())
	}
}

// Default closed: a service built with zero options stores trust records, but issue and submit
// answer 503 and never create a task.
func TestRecoveryDisabledServiceRegistersButNeverIssuesOrSubmits(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Recovery = lineage.NewRecoveryService(st, lineage.RecoveryOptions{})
	cookie := loginAdmin(t, srv)
	pub := newRecoveryPublicKey(t)

	if rec := adminCall(t, srv, cookie, http.MethodPost, "/api/hub/protocol/recovery/keys", recoveryKeyJSON(t, "key-a", pub)); rec.Code != http.StatusOK {
		t.Fatalf("preconfigure key while closed = %d %s", rec.Code, rec.Body.String())
	}
	if rec := adminCall(t, srv, cookie, http.MethodPost, "/api/hub/protocol/recovery/profiles", recoveryProfileJSON(t, "profile-a", "v1")); rec.Code != http.StatusOK {
		t.Fatalf("preconfigure profile while closed = %d %s", rec.Code, rec.Body.String())
	}
	rec := adminCall(t, srv, cookie, http.MethodPost, "/api/hub/protocol/recovery/challenges", recoveryChallengeJSON("", "0"))
	if rec.Code != http.StatusServiceUnavailable || recoveryErrorCode(t, rec) != "verification_unavailable" {
		t.Fatalf("issue while closed = %d %s", rec.Code, rec.Body.String())
	}
	rec = adminCall(t, srv, cookie, http.MethodPost, "/api/hub/protocol/recovery/tasks/"+recoveryTaskID+"/attestation", recoveryAttestationStub(recoveryTaskID))
	if rec.Code != http.StatusServiceUnavailable || recoveryErrorCode(t, rec) != "verification_unavailable" {
		t.Fatalf("submit while closed = %d %s", rec.Code, rec.Body.String())
	}
}

// The admin sees every task. A target device sees its own task detail with the nonce. Other
// callers are refused. Lists carry metadata only, so no caller sees a nonce in a list.
func TestRecoveryTaskReadsAreScopedAndListsHideNonces(t *testing.T) {
	fx := newRecoveryFixture(t)
	defer fx.cleanup()
	detail := "/api/hub/protocol/recovery/tasks/" + recoveryTaskID
	list := "/api/hub/protocol/recovery/tasks?lineageId=x0"

	admin := adminCall(t, fx.srv, fx.cookie, http.MethodGet, detail, "")
	if admin.Code != http.StatusOK || len(decodeRecoveryTask(t, admin).Challenge.Nonce) != 32 {
		t.Fatalf("admin task detail = %d %s", admin.Code, admin.Body.String())
	}
	owner := deviceCall(t, fx.srv, fx.owner, http.MethodGet, detail, "")
	if owner.Code != http.StatusOK || len(decodeRecoveryTask(t, owner).Challenge.Nonce) != 32 {
		t.Fatalf("target device task detail = %d %s", owner.Code, owner.Body.String())
	}
	for name, token := range map[string]string{"same-repo device": fx.sameRepo, "other-repo device": fx.foreign} {
		rec := deviceCall(t, fx.srv, token, http.MethodGet, detail, "")
		if rec.Code != http.StatusForbidden || recoveryErrorCode(t, rec) != "recovery_forbidden" {
			t.Fatalf("%s task detail = %d %s", name, rec.Code, rec.Body.String())
		}
	}

	adminList := adminCall(t, fx.srv, fx.cookie, http.MethodGet, list, "")
	if adminList.Code != http.StatusOK || len(decodeRecoveryTaskList(t, adminList)) != 1 || !strings.Contains(adminList.Body.String(), `"nonce":null`) {
		t.Fatalf("admin task list = %d %s", adminList.Code, adminList.Body.String())
	}
	ownerList := deviceCall(t, fx.srv, fx.owner, http.MethodGet, list, "")
	if ownerList.Code != http.StatusOK || len(decodeRecoveryTaskList(t, ownerList)) != 1 || !strings.Contains(ownerList.Body.String(), `"nonce":null`) {
		t.Fatalf("target device task list = %d %s", ownerList.Code, ownerList.Body.String())
	}
	sameRepoList := deviceCall(t, fx.srv, fx.sameRepo, http.MethodGet, list, "")
	if sameRepoList.Code != http.StatusOK || len(decodeRecoveryTaskList(t, sameRepoList)) != 0 {
		t.Fatalf("same-repo device sees another device's task = %d %s", sameRepoList.Code, sameRepoList.Body.String())
	}
	foreignList := deviceCall(t, fx.srv, fx.foreign, http.MethodGet, list, "")
	if foreignList.Code != http.StatusForbidden || recoveryErrorCode(t, foreignList) != "recovery_forbidden" {
		t.Fatalf("other-repo device task list = %d %s", foreignList.Code, foreignList.Body.String())
	}

	if rec := adminCall(t, fx.srv, fx.cookie, http.MethodGet, "/api/hub/protocol/recovery/tasks/verify-task-missing", ""); rec.Code != http.StatusNotFound || recoveryErrorCode(t, rec) != "recovery_not_found" {
		t.Fatalf("missing task = %d %s", rec.Code, rec.Body.String())
	}
	if rec := adminCall(t, fx.srv, fx.cookie, http.MethodGet, "/api/hub/protocol/recovery/tasks", ""); rec.Code != http.StatusBadRequest || recoveryErrorCode(t, rec) != "recovery_invalid" {
		t.Fatalf("task list without lineageId = %d %s", rec.Code, rec.Body.String())
	}
}

// A signed failed report is a terminal receipt with HTTP 200, not an error. A forged signature is a
// 400 and consumes nothing. A different report for the finished task is a 409.
func TestRecoveryAttestationReceiptsAndForgery(t *testing.T) {
	fx := newRecoveryFixture(t)
	defer fx.cleanup()
	submit := "/api/hub/protocol/recovery/tasks/" + recoveryTaskID + "/attestation"
	detail := "/api/hub/protocol/recovery/tasks/" + recoveryTaskID

	failed := lineage.RecoveryReport{
		Version:     lineage.AttestationVersion,
		VerifierID:  "verifier-a",
		Challenge:   fx.task.Challenge,
		Outcome:     lineage.OutcomeFailed,
		Observation: lineage.RecoveryObservation{OriginalSessionID: "native-session-a", ExitCode: 1},
	}
	att, err := failed.Sign(fx.verifierKey)
	if err != nil {
		t.Fatal(err)
	}

	forged := att
	forged.Signature = append([]byte(nil), att.Signature...)
	forged.Signature[0] ^= 0xff
	rec := adminCall(t, fx.srv, fx.cookie, http.MethodPost, submit, mustJSON(t, forged))
	if rec.Code != http.StatusBadRequest || recoveryErrorCode(t, rec) != "recovery_invalid" {
		t.Fatalf("forged signature = %d %s", rec.Code, rec.Body.String())
	}
	if got := decodeRecoveryTask(t, adminCall(t, fx.srv, fx.cookie, http.MethodGet, detail, "")); got.State != lineage.RecoveryTaskIssued {
		t.Fatalf("forged report changed the task: state %q", got.State)
	}

	rec = adminCall(t, fx.srv, fx.cookie, http.MethodPost, submit, mustJSON(t, att))
	if rec.Code != http.StatusOK {
		t.Fatalf("signed failed report = %d %s", rec.Code, rec.Body.String())
	}
	receipt := decodeRecoveryTask(t, rec)
	if receipt.State != lineage.RecoveryTaskFailed || receipt.FinishedAt == nil || receipt.AcceptanceID != "" {
		t.Fatalf("failed receipt = %+v", receipt)
	}

	repeat := adminCall(t, fx.srv, fx.cookie, http.MethodPost, submit, mustJSON(t, att))
	if repeat.Code != http.StatusOK || decodeRecoveryTask(t, repeat).State != lineage.RecoveryTaskFailed {
		t.Fatalf("repeated report = %d %s", repeat.Code, repeat.Body.String())
	}

	unproven := lineage.RecoveryReport{
		Version:     lineage.AttestationVersion,
		VerifierID:  "verifier-a",
		Challenge:   fx.task.Challenge,
		Outcome:     lineage.OutcomeUnproven,
		Observation: lineage.RecoveryObservation{OriginalSessionID: "native-session-a"},
	}
	other, err := unproven.Sign(fx.verifierKey)
	if err != nil {
		t.Fatal(err)
	}
	rec = adminCall(t, fx.srv, fx.cookie, http.MethodPost, submit, mustJSON(t, other))
	if rec.Code != http.StatusConflict || recoveryErrorCode(t, rec) != "recovery_conflict" {
		t.Fatalf("different report for a finished task = %d %s", rec.Code, rec.Body.String())
	}
}

func TestRecoveryTTLBoundsAreChecked(t *testing.T) {
	if d, ok := recoveryTTL(0); !ok || d != 0 {
		t.Fatalf("ttl 0 = %v %v, want the core default", d, ok)
	}
	if d, ok := recoveryTTL(1); !ok || d != time.Second {
		t.Fatalf("ttl 1 = %v %v", d, ok)
	}
	if d, ok := recoveryTTL(maxRecoveryTTLSeconds); !ok || d != time.Hour {
		t.Fatalf("ttl max = %v %v", d, ok)
	}
	for _, seconds := range []int64{-1, maxRecoveryTTLSeconds + 1, math.MaxInt64, math.MinInt64} {
		if _, ok := recoveryTTL(seconds); ok {
			t.Fatalf("ttl %d accepted", seconds)
		}
	}
}

// The error mapping must not echo the wrapped text. Every message here carries a path-like secret.
func TestRecoveryErrorMappingHidesDetails(t *testing.T) {
	const secret = "/private/raw/secret"
	cases := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"forbidden", fmt.Errorf("%s: %w", secret, lineage.ErrForbidden), http.StatusForbidden, "recovery_forbidden"},
		{"missing", fmt.Errorf("%s: %w", secret, lineage.ErrMissing), http.StatusNotFound, "recovery_not_found"},
		{"fenced", fmt.Errorf("%s: %w", secret, lineage.ErrFenced), http.StatusConflict, "recovery_fenced"},
		{"checkpoint lag", fmt.Errorf("%s: %w", secret, lineage.ErrCheckpointLag), http.StatusConflict, "recovery_checkpoint_lag"},
		{"conflict", fmt.Errorf("%s: %w", secret, lineage.ErrConflict), http.StatusConflict, "recovery_conflict"},
		{"unsupported", fmt.Errorf("%s: %w", secret, lineage.ErrUnsupported), http.StatusServiceUnavailable, "verification_unavailable"},
		{"recovery invalid", fmt.Errorf("%s: %w", secret, lineage.ErrRecoveryInvalid), http.StatusBadRequest, "recovery_invalid"},
		{"attestation signature", fmt.Errorf("%s: %w", secret, lineage.ErrAttestationSignature), http.StatusBadRequest, "recovery_invalid"},
		{"unexpected", errors.New(secret), http.StatusInternalServerError, "recovery_internal_error"},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		recoveryError(rec, tc.err)
		if rec.Code != tc.status {
			t.Fatalf("%s status = %d, want %d", tc.name, rec.Code, tc.status)
		}
		if code := recoveryErrorCode(t, rec); code != tc.code {
			t.Fatalf("%s code = %q, want %q", tc.name, code, tc.code)
		}
		if strings.Contains(rec.Body.String(), "secret") || strings.Contains(rec.Body.String(), "private") {
			t.Fatalf("%s leaked the wrapped text: %s", tc.name, rec.Body.String())
		}
	}
}
