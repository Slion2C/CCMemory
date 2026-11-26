package runnerengine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agents/codex"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/devices"
	"agentrepo/internal/platform/fileidentity"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/contentfs"
	hubhttp "agentrepo/internal/testsupport/hubhttp"
	"agentrepo/internal/transport/hubclient"
)

// liveHTTPFixture drives the live worker against a real loopback Hub backed by
// SQLite and a CAS. It replaces the app-level fixture now that the worker lives
// in this package.
type liveHTTPFixture struct {
	t       *testing.T
	ctx     context.Context
	hubDir  string
	cfg     Config
	item    sessions.Session
	copy    lineage.Copy
	runtime lineage.Runtime
	client  *hubclient.ControlClient
	token   string
}

func newLiveHTTPFixture(t *testing.T) *liveHTTPFixture {
	t.Helper()
	const password = "test-hub-password"
	hub := hubhttp.StartHubHTTP(t, password)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	client := &hubclient.ControlClient{HubURL: hub.URL}
	addr := hub.URL[len("http://"):]

	cookie := liveHTTPLogin(t, ctx, addr, password)
	status, raw, _ := liveHTTPAdminJSON(t, ctx, addr, "/api/hub/devices/pairing-tokens", cookie, `{"deviceName":"synthetic-live-http","allowedRepos":["*"],"confirmAllRepos":true}`)
	var pair devices.PairingToken
	if err := json.Unmarshal(raw, &pair); err != nil || status != http.StatusOK || pair.Token == "" {
		t.Fatalf("temporary pairing: HTTP %d, %v, %s", status, err, raw)
	}
	runtime := lineage.Runtime{DeviceID: "dev_livehttp00000000000000000001", ID: "rt_livehttp000000000000000000001", MachineID: "synthetic-live-machine"}
	token, err := client.Pair(ctx, devices.PairInput{Token: pair.Token, DeviceID: runtime.DeviceID, RuntimeID: runtime.ID, Name: "synthetic-live-http", OS: "test", Arch: "amd64"})
	if err != nil {
		t.Fatalf("pair temporary device over HTTP: %v", err)
	}
	item, _ := newCaptureClaude(t)
	item.RepoKey = "local:synthetic-live-http"
	home, err := filepath.EvalSymlinks(item.Home)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := fileidentity.ID(item.File)
	if err != nil {
		t.Fatal(err)
	}
	c := lineage.Copy{ID: "live-http-copy", DeviceID: runtime.DeviceID, HomeID: home, FileInstanceID: identity, NativeKey: item.Key, LineageID: "live-http-lineage"}
	f := &liveHTTPFixture{t: t, ctx: ctx, hubDir: hub.DataDir, item: item, copy: c, runtime: runtime, client: client, token: token,
		cfg: Config{DataDir: t.TempDir(), HubURL: hub.URL, State: agentstate.New(claude.State{}, codex.State{}), DeltaInterval: time.Minute, CanonicalInterval: time.Minute, DeltaBytesPerHour: 32 << 20, LiveProjection: true}}
	result := f.action("runtime.register", nil)
	if result.Runtime == nil {
		t.Fatal("runtime.register did not return a runtime")
	}
	f.runtime = *result.Runtime
	f.action("lineage.create", func(q *lineage.Request) { q.RepoKey = item.RepoKey })
	f.action("copy.register", nil)
	f.action("observer.register", func(q *lineage.Request) {
		q.Base, q.LocalHead, q.WantLease = lineage.EmptyHead(), lineage.EmptyHead(), true
	})
	return f
}

func liveHTTPLogin(t *testing.T, ctx context.Context, addr, password string) string {
	t.Helper()
	status, raw, cookies := liveHTTPAdminJSON(t, ctx, addr, "/api/auth/login", "", `{"password":"`+password+`"}`)
	if status != http.StatusOK {
		t.Fatalf("temporary administrator login: HTTP %d, %s", status, raw)
	}
	for _, c := range cookies {
		if c.Name == "agentrepo_session" {
			return c.Value
		}
	}
	t.Fatal("temporary administrator login did not issue a session")
	return ""
}

func liveHTTPAdminJSON(t *testing.T, ctx context.Context, addr, path, cookie, body string) (int, []byte, []*http.Cookie) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+path, bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://"+addr)
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: "agentrepo_session", Value: cookie})
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, raw, res.Cookies()
}

func (f *liveHTTPFixture) action(action string, change func(*lineage.Request)) lineage.Result {
	f.t.Helper()
	q := lineage.Request{Version: lineage.Version, Action: action, RequestID: newRequestID(), Runtime: f.runtime, LineageID: f.copy.LineageID, Copy: f.copy}
	if change != nil {
		change(&q)
	}
	result, err := f.client.ProtocolAction(f.ctx, f.token, q)
	if err != nil {
		f.t.Fatalf("%s over real Hub HTTP: %v", action, err)
	}
	return result
}

func (f *liveHTTPFixture) worker() *LiveSync {
	f.t.Helper()
	source := fixedSource{items: []sessions.Session{f.item}}
	adapters := map[string]sessions.TranscriptAdapter{claude.Agent: claude.Transcript{}}
	protocol := runnerProtocol(f.cfg, source, f.client, nil, adapters)
	protocol.DeferBodies = true
	worker := NewLiveSync(f.cfg, protocol, source, f.client, adapters)
	f.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := worker.ClosePreparations(ctx); err != nil {
			f.t.Errorf("close live preparations: %v", err)
		}
	})
	return worker
}

func (f *liveHTTPFixture) snapshot() (lineage.Snapshot, lineage.State) {
	f.t.Helper()
	snapshot, err := f.client.ProtocolSnapshot(f.ctx, f.token)
	if err != nil {
		f.t.Fatalf("real Hub snapshot: %v", err)
	}
	for _, state := range snapshot.States {
		if state.ID == f.copy.LineageID {
			return snapshot, state
		}
	}
	f.t.Fatal("registered lineage absent from HTTP snapshot")
	return lineage.Snapshot{}, lineage.State{}
}

func (f *liveHTTPFixture) cas(digest string) []byte {
	f.t.Helper()
	if !lineage.ValidHash(digest) {
		f.t.Fatalf("invalid CAS reference %q", digest)
	}
	raw, err := os.ReadFile(filepath.Join(contentfs.ObjectsDir(f.hubDir), digest[:2], digest))
	if err != nil {
		f.t.Fatalf("read real Hub CAS %s: %v", digest, err)
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != digest {
		f.t.Fatalf("real Hub CAS digest mismatch for %s", digest)
	}
	return raw
}
