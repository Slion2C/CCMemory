package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	runner "agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/testsupport"

	"github.com/coder/websocket"
)

const nativeID = "11111111-1111-4111-8111-111111111111"

const hubPassword = "hub-test-password"

func TestLocalHubAndRunnerStartAndStop(t *testing.T) {
	for _, kind := range []Kind{Local, Hub, Runner} {
		t.Run(string(kind), func(t *testing.T) {
			data := t.TempDir()
			ctx, cancel := context.WithCancel(context.Background())
			proc := start(t, ctx, Config{
				Kind:    kind,
				Port:    0,
				DataDir: data,

				Assets: testAssets(), AgentConfig: AgentConfig{CodexHome: t.TempDir(),
					ClaudeHome: t.TempDir()},
			})
			if proc.info.Kind != kind {
				t.Fatalf("kind = %s", proc.info.Kind)
			}
			if kind == Runner {
				if proc.info.Addr != "" {
					t.Fatalf("runner must not listen, addr = %s", proc.info.Addr)
				}
				if _, err := os.Stat(testsupport.DatabasePath(data)); !os.IsNotExist(err) {
					t.Fatalf("runner created a database: %v", err)
				}
			} else if !strings.HasPrefix(proc.info.Addr, "127.0.0.1:") {
				t.Fatalf("addr = %s", proc.info.Addr)
			}
			cancel()
			proc.wait(t)
		})
	}
}

func TestRunnerDoesNotDialHub(t *testing.T) {
	var hits atomic.Int32
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		hits.Add(1)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	proc := start(t, ctx, Config{
		Kind:    Runner,
		DataDir: t.TempDir(), RunnerConfig: RunnerConfig{HubURL: "http://" + ln.Addr().String() + "/pair"},
	})
	time.Sleep(100 * time.Millisecond)
	cancel()
	proc.wait(t)
	if hits.Load() != 0 {
		t.Fatalf("runner dialed the hub %d times", hits.Load())
	}
}

func TestRunnerRejectsBadHubURL(t *testing.T) {
	err := Run(context.Background(), Config{Kind: Runner, DataDir: t.TempDir(), RunnerConfig: RunnerConfig{HubURL: "not a url"}})
	if err == nil {
		t.Fatal("expected an invalid hub url error")
	}
}

func TestLocalModePersistsAttributesAndLeavesNativeFiles(t *testing.T) {
	data := t.TempDir()
	home := t.TempDir()
	cwd := t.TempDir()
	native := writeCodex(t, home, cwd)
	before := snapshot(t, native)
	key := sessions.Key("codex", nativeID)
	meta := filepath.Join(data, "metadata.json")
	original := []byte("{\"" + key + "\":{\"title\":\"来自旧文件\",\"favorite\":true,\"hidden\":false}}\n")
	if err := os.WriteFile(meta, original, 0o600); err != nil {
		t.Fatal(err)
	}
	metaBefore := snapshot(t, meta)

	ctx, cancel := context.WithCancel(context.Background())
	proc := start(t, ctx, Config{
		Kind: Local, Port: 0, DataDir: data, Assets: testAssets(), AgentConfig: AgentConfig{CodexHome: home},
	})
	listed := getSessions(t, proc.info.Addr)
	if listed.MetadataError != "" || len(listed.Sessions) != 1 || listed.Sessions[0].Title != "来自旧文件" || !listed.Sessions[0].Favorite {
		t.Fatalf("list = %+v", listed)
	}
	patchSession(t, proc.info.Addr, key, `{"title":"网页改名","hidden":true}`, http.StatusOK)
	cancel()
	proc.wait(t)
	metaBefore.unchanged(t, meta)
	before.unchanged(t, native)

	ctx, cancel = context.WithCancel(context.Background())
	hubProc := start(t, ctx, Config{
		Kind: Hub, Port: 0, DataDir: data, Assets: testAssets(), HubConfig: HubConfig{AdminPassword: hubPassword},
	})
	cookie := loginAdmin(t, hubProc.info.Addr)
	listed = getSessionsAuth(t, hubProc.info.Addr, cookie)
	if len(listed.Sessions) != 1 || listed.Sessions[0].Title != "网页改名" || !listed.Sessions[0].Favorite || !listed.Sessions[0].Hidden {
		t.Fatalf("hub list = %+v", listed)
	}
	cancel()
	hubProc.wait(t)
	metaBefore.unchanged(t, meta)
	before.unchanged(t, native)
}

func TestLocalFailsWithoutTouchingDBWhileHubHoldsLock(t *testing.T) {
	data := t.TempDir()
	home := t.TempDir()
	writeCodex(t, home, t.TempDir())

	ctx, cancel := context.WithCancel(context.Background())
	localProc := start(t, ctx, Config{
		Kind: Local, Port: 0, DataDir: data, Assets: testAssets(), AgentConfig: AgentConfig{CodexHome: home},
	})
	seeded := getSessions(t, localProc.info.Addr)
	if len(seeded.Sessions) != 1 || seeded.Sessions[0].ID != nativeID {
		t.Fatalf("seed list = %+v", seeded)
	}
	cancel()
	localProc.wait(t)

	ctx, cancel = context.WithCancel(context.Background())
	hubProc := start(t, ctx, Config{
		Kind: Hub, Port: 0, DataDir: data, Assets: testAssets(), HubConfig: HubConfig{AdminPassword: hubPassword},
	})
	defer cancel()
	cookie := loginAdmin(t, hubProc.info.Addr)
	before := getSessionsAuth(t, hubProc.info.Addr, cookie)
	if len(before.Sessions) != 1 || before.Sessions[0].ID != nativeID {
		t.Fatalf("hub list before = %+v", before)
	}
	dbBefore := snapshotTree(t, filepath.Dir(testsupport.DatabasePath(data)))

	err := Run(context.Background(), Config{
		Kind:    Local,
		Port:    0,
		DataDir: data,

		Assets: testAssets(), AgentConfig: AgentConfig{CodexHome: t.TempDir()},
	})
	if err == nil || !strings.Contains(err.Error(), "已被另一个 AgentRepo 服务占用") {
		t.Fatalf("local must fail while hub holds the lock, err = %v", err)
	}
	dbBefore.unchanged(t)
	after := getSessionsAuth(t, hubProc.info.Addr, cookie)
	if len(after.Sessions) != 1 || after.Sessions[0].ID != nativeID || after.Sessions[0].Title != before.Sessions[0].Title {
		t.Fatalf("hub catalog changed while the lock was held: before %+v after %+v", before, after)
	}
}

func TestShutdownWaitsForInFlightRefresh(t *testing.T) {
	const secondID = "22222222-2222-4222-8222-222222222222"
	data := t.TempDir()
	home := t.TempDir()
	cwd := t.TempDir()
	writeCodex(t, home, cwd)

	started := make(chan struct{})
	release := make(chan struct{})
	ready := make(chan struct{})
	var once sync.Once
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- Run(ctx, Config{
			Kind:    Local,
			Port:    0,
			DataDir: data,

			Assets:          testAssets(),
			RefreshInterval: 20 * time.Millisecond,

			Ready: func(Info) { close(ready) }, AgentConfig: AgentConfig{CodexHome: home,
				ClaudeHome: t.TempDir()}, LocalConfig: LocalConfig{BeforePersist: func(items []sessions.Session) {
				for _, item := range items {
					if item.ID != secondID {
						continue
					}
					once.Do(func() { close(started) })
					<-release
					return
				}
			}},
		})
	}()

	select {
	case <-ready:
	case err := <-errCh:
		t.Fatalf("exited before ready: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("startup timed out")
	}
	// Startup already persisted the original session. The file added now is
	// visible only to a later scan, so it reaches SQLite only if that refresh
	// is allowed to finish after shutdown begins.
	writeCodexSession(t, home, cwd, secondID, "rollout-second.jsonl")

	select {
	case <-started:
	case err := <-errCh:
		t.Fatalf("exited before refresh reached the new session: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("background refresh did not observe the new session")
	}

	cancel()
	select {
	case err := <-errCh:
		t.Fatalf("shutdown returned while the refresh was still before persist: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not finish after the in-flight refresh")
	}

	svc, err := testsupport.OpenHub(data)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	items, _, err := svc.List()
	if err != nil {
		t.Fatal(err)
	}
	foundOriginal, foundSecond := false, false
	for _, item := range items {
		switch item.ID {
		case nativeID:
			foundOriginal = true
		case secondID:
			foundSecond = true
		}
	}
	if !foundOriginal || !foundSecond {
		t.Fatalf("snapshot after shutdown = %+v", items)
	}
}

func TestHubPublicOriginAndLocalLoopback(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	data := t.TempDir()
	proc := start(t, ctx, Config{
		Kind: Hub, Port: 0, DataDir: data, Assets: testAssets(), HubConfig: HubConfig{AdminPassword: hubPassword,
			PublicOrigins: []string{"https://hub.example.com"}, TrustTailscaleServe: true},
	})
	status := requestAs(t, proc.info.Addr, http.MethodGet, "/api/auth/status", "hub.example.com", "https://hub.example.com", "")
	if status != http.StatusOK {
		t.Fatalf("external origin status = %d", status)
	}
	proxied := requestAs(t, proc.info.Addr, http.MethodPost, "/api/auth/login", proc.info.Addr, "https://hub.example.com", `{"password":"nope"}`)
	if proxied != http.StatusUnauthorized {
		t.Fatalf("proxied https login = %d", proxied)
	}
	rejected := requestAs(t, proc.info.Addr, http.MethodGet, "/api/auth/status", "evil.example", "https://hub.example.com", "")
	if rejected != http.StatusForbidden {
		t.Fatalf("untrusted host = %d", rejected)
	}
	cancel()
	proc.wait(t)

	err := Run(context.Background(), Config{
		Kind: Hub, DataDir: t.TempDir(), Assets: testAssets(), HubConfig: HubConfig{PublicOrigins: []string{"https://hub.example.com/app"}, TrustTailscaleServe: true},
	})
	if err == nil || !strings.Contains(err.Error(), "公开来源") {
		t.Fatalf("bad origin err = %v", err)
	}

	localCtx, localCancel := context.WithCancel(context.Background())
	defer localCancel()
	localData := t.TempDir()
	home := t.TempDir()
	writeCodex(t, home, t.TempDir())
	localProc := start(t, localCtx, Config{
		Kind: Local, Port: 0, DataDir: localData, Assets: testAssets(), AgentConfig: AgentConfig{CodexHome: home}, HubConfig: HubConfig{PublicOrigins: []string{"https://hub.example.com"}},
	})
	if got := requestAs(t, localProc.info.Addr, http.MethodGet, "/api/auth/status", "hub.example.com", "https://hub.example.com", ""); got != http.StatusForbidden {
		t.Fatalf("local external origin = %d", got)
	}
	if got := requestAs(t, localProc.info.Addr, http.MethodGet, "/api/auth/status", localProc.info.Addr, "http://"+localProc.info.Addr, ""); got != http.StatusOK {
		t.Fatalf("local loopback = %d", got)
	}
	localCancel()
	localProc.wait(t)
}

func requestAs(t *testing.T, addr, method, path, host, origin, body string) int {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, "http://"+addr+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	if method != http.MethodGet && method != http.MethodHead {
		req.Header.Set("Content-Type", "application/json")
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, res.Body)
	return res.StatusCode
}

func TestHubShutdownClosesRunnersBeforeDatabase(t *testing.T) {
	data := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	proc := start(t, ctx, Config{
		Kind: Hub, Port: 0, DataDir: data, Assets: testAssets(), HubConfig: HubConfig{AdminPassword: hubPassword},
	})
	addr := proc.info.Addr
	cookie := loginAdmin(t, addr)
	code, raw := hubJSON(t, addr, http.MethodPost, "/api/hub/devices/pairing-tokens", cookie, `{"deviceName":"desk","allowedRepos":["*"],"confirmAllRepos":true}`)
	var pairing struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &pairing); err != nil || code != http.StatusOK {
		t.Fatalf("pairing = %d %v", code, err)
	}
	const (
		deviceID  = "dev_shutdown0000000000000000001"
		runtimeID = "rt_shutdown00000000000000000001"
	)
	pairBody := `{"token":"` + pairing.Token + `","deviceId":"` + deviceID + `","runtimeId":"` + runtimeID + `","name":"desk","os":"test","arch":"amd64","hostname":"h","capabilities":{"agents":[]}}`
	pairedCode, pairedRaw := hubJSON(t, addr, http.MethodPost, "/api/hub/devices/pair", "", pairBody)
	var paired struct {
		DeviceToken string `json:"deviceToken"`
	}
	if err := json.Unmarshal(pairedRaw, &paired); err != nil || pairedCode != http.StatusOK || paired.DeviceToken == "" {
		t.Fatalf("pair = %d %s", pairedCode, pairedRaw)
	}
	conn, _, err := websocket.Dial(ctx, "ws://"+addr+"/api/hub/runner/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + paired.DeviceToken}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()
	hello, err := json.Marshal(map[string]string{"type": "hello", "runtimeId": runtimeID})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	ackCtx, ackCancel := context.WithTimeout(ctx, 2*time.Second)
	_, _, err = conn.Read(ackCtx)
	ackCancel()
	if err != nil {
		t.Fatal(err)
	}

	cancel()
	readCtx, readCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer readCancel()
	_, _, err = conn.Read(readCtx)
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("silent runner socket stayed open after shutdown: %v", err)
	}
	if err := proc.errWithin(t, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(data); err != nil {
		t.Fatalf("database still held after shutdown: %v", err)
	}
}

func TestShutdownJoinsHTTPServerBeforeClosingDatabase(t *testing.T) {
	data := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	proc := start(t, ctx, Config{
		Kind: Hub, Port: 0, DataDir: data, Assets: testAssets(), HubConfig: HubConfig{AdminPassword: hubPassword},
	})
	conn, err := net.Dial("tcp", proc.info.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Headers stay incomplete, so the accepted connection remains in flight.
	// Serve returns as soon as the listener closes; Shutdown must not.
	if _, err := io.WriteString(conn, "GET /api/auth/status HTTP/1.1\r\nHost: "+proc.info.Addr+"\r\n"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-proc.err:
		t.Fatalf("Run returned while Shutdown still had an accepted request: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	_ = conn.Close()
	if err := proc.errWithin(t, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(data); err != nil {
		t.Fatalf("database still held after shutdown: %v", err)
	}
}

func TestRunnerRequiresHubWhenPairing(t *testing.T) {
	err := Run(context.Background(), Config{
		Kind: Runner, DataDir: t.TempDir(), RunnerConfig: RunnerConfig{PairToken: "arp_example"},
	})
	if err == nil || !strings.Contains(err.Error(), "缺少 Hub 地址") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunnerPairRestartAndRevoke(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hubProc := start(t, ctx, Config{
		Kind: Hub, Port: 0, DataDir: t.TempDir(), Assets: testAssets(), HubConfig: HubConfig{AdminPassword: hubPassword},
	})
	defer func() { cancel(); hubProc.wait(t) }()
	addr := hubProc.info.Addr
	cookie := loginAdmin(t, addr)

	code, raw := hubJSON(t, addr, http.MethodPost, "/api/hub/devices/pairing-tokens", cookie, `{"deviceName":"desk","allowedRepos":["*"],"confirmAllRepos":true}`)
	var pairing struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &pairing); err != nil || code != http.StatusOK || !strings.HasPrefix(pairing.Token, "arp_") {
		t.Fatalf("pairing status = %d prefix-ok = %v", code, strings.HasPrefix(pairing.Token, "arp_"))
	}

	missing := filepath.Join(t.TempDir(), "missing-agent.exe")
	runnerData := t.TempDir()
	runnerCtx, runnerCancel := context.WithCancel(context.Background())
	runnerProc := start(t, runnerCtx, Config{
		Kind: Runner, DataDir: runnerData, AgentConfig: AgentConfig{CodexBin: missing, ClaudeBin: missing}, RunnerConfig: RunnerConfig{HubURL: "http://" + addr,
			PairToken: pairing.Token, DeviceName: "desk"},
	})
	first := waitDevice(t, addr, cookie, func(device deviceView) bool {
		return device.Online && device.OS != "" && device.RuntimeID != "" && device.Status == "active"
	})

	again, againBody := hubJSON(t, addr, http.MethodPost, "/api/hub/devices/pair", "", `{
		"token":"`+pairing.Token+`",
		"deviceId":"dev_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"runtimeId":"rt_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		"name":"desk","os":"test","arch":"amd64","hostname":"h",
		"capabilities":{"agents":[]}
	}`)
	if again != http.StatusUnauthorized {
		t.Fatalf("reused pairing code = %d %s", again, againBody)
	}

	runnerCancel()
	runnerProc.wait(t)

	restartCtx, restartCancel := context.WithCancel(context.Background())
	defer restartCancel()
	restart := start(t, restartCtx, Config{
		Kind: Runner, DataDir: runnerData, AgentConfig: AgentConfig{CodexBin: missing, ClaudeBin: missing}, RunnerConfig: RunnerConfig{HubURL: "http://" + addr},
	})
	second := waitDevice(t, addr, cookie, func(device deviceView) bool {
		return device.ID == first.ID && device.Online && device.RuntimeID != "" && device.RuntimeID != first.RuntimeID
	})
	saved := readDeviceFile(t, runnerData)
	if saved.DeviceID != first.ID || saved.DeviceID != second.ID || !strings.HasPrefix(saved.Token, "ard_") || strings.Contains(saved.Raw, "runtime") {
		t.Fatalf("device file id = %s token-prefix = %v", saved.DeviceID, strings.HasPrefix(saved.Token, "ard_"))
	}

	revoked, revokedBody := hubJSON(t, addr, http.MethodPost, "/api/hub/devices/"+first.ID+"/revoke", cookie, `{}`)
	if revoked != http.StatusOK {
		t.Fatalf("revoke = %d %s", revoked, revokedBody)
	}
	err := restart.errWithin(t, 12*time.Second)
	if !errors.Is(err, runner.ErrUnauthorized) {
		t.Fatalf("runner after revoke = %v", err)
	}
	offline := waitDevice(t, addr, cookie, func(device deviceView) bool {
		return device.ID == first.ID && device.Status == "revoked" && !device.Online
	})
	if offline.RuntimeID == "" {
		t.Fatal("revoked device dropped its last runtime id")
	}

	ready := make(chan Info, 1)
	rejectedCtx, rejectedCancel := context.WithCancel(context.Background())
	t.Cleanup(rejectedCancel)
	rejected := make(chan error, 1)
	go func() {
		rejected <- Run(rejectedCtx, Config{
			Kind: Runner, DataDir: runnerData,

			Ready: func(info Info) { ready <- info }, AgentConfig: AgentConfig{CodexBin: missing, ClaudeBin: missing}, RunnerConfig: RunnerConfig{HubURL: "http://" + addr},
		})
	}()
	select {
	case err := <-rejected:
		if !errors.Is(err, runner.ErrUnauthorized) {
			t.Fatalf("reconnect after revoke = %v", err)
		}
	case info := <-ready:
		t.Fatalf("revoked runner became ready: %+v", info)
	case <-time.After(12 * time.Second):
		t.Fatal("revoked runner did not stop")
	}
}

func TestCorruptMetadataSurfacesOnLocalHTTP(t *testing.T) {
	data := t.TempDir()
	home := t.TempDir()
	writeCodex(t, home, t.TempDir())
	meta := filepath.Join(data, "metadata.json")
	corrupt := []byte(`{"broken": `)
	if err := os.WriteFile(meta, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, meta)
	ctx, cancel := context.WithCancel(context.Background())
	proc := start(t, ctx, Config{
		Kind: Local, Port: 0, DataDir: data, Assets: testAssets(), AgentConfig: AgentConfig{CodexHome: home},
	})
	listed := getSessions(t, proc.info.Addr)
	if len(listed.Sessions) != 1 || !strings.Contains(listed.MetadataError, "损坏") {
		t.Fatalf("banner missing: %+v", listed)
	}
	patchSession(t, proc.info.Addr, sessions.Key("codex", nativeID), `{"title":"不应写入"}`, http.StatusConflict)
	cancel()
	proc.wait(t)
	before.unchanged(t, meta)
}

type running struct {
	info Info
	err  chan error
}

func start(t *testing.T, ctx context.Context, cfg Config) *running {
	t.Helper()
	ready := make(chan Info, 1)
	cfg.Ready = func(info Info) { ready <- info }
	proc := &running{err: make(chan error, 1)}
	go func() { proc.err <- Run(ctx, cfg) }()
	select {
	case proc.info = <-ready:
		return proc
	case err := <-proc.err:
		t.Fatalf("exited before ready: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("startup timed out")
	}
	return nil
}

func (p *running) wait(t *testing.T) {
	t.Helper()
	if err := p.errWithin(t, 10*time.Second); err != nil {
		t.Fatal(err)
	}
}

func (p *running) errWithin(t *testing.T, limit time.Duration) error {
	t.Helper()
	select {
	case err := <-p.err:
		return err
	case <-time.After(limit):
		t.Fatal("shutdown timed out")
	}
	return nil
}

type deviceView struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	RuntimeID string `json:"runtimeId"`
	OS        string `json:"os"`
	Online    bool   `json:"online"`
}

func loginAdmin(t *testing.T, addr string) string {
	t.Helper()
	code, raw, cookies := hubDo(t, addr, http.MethodPost, "/api/auth/login", "", `{"password":"`+hubPassword+`"}`)
	if code != http.StatusOK {
		t.Fatalf("login = %d %s", code, raw)
	}
	for _, cookie := range cookies {
		if cookie.Name == "agentrepo_session" && cookie.Value != "" {
			return cookie.Value
		}
	}
	t.Fatal("login did not set a session cookie")
	return ""
}

func getSessionsAuth(t *testing.T, addr, cookie string) sessionList {
	t.Helper()
	code, raw, _ := hubDo(t, addr, http.MethodGet, "/api/sessions", cookie, "")
	if code != http.StatusOK {
		t.Fatalf("GET = %d %s", code, raw)
	}
	var listed sessionList
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return listed
}

func hubJSON(t *testing.T, addr, method, path, cookie, body string) (int, []byte) {
	t.Helper()
	code, raw, _ := hubDo(t, addr, method, path, cookie, body)
	return code, raw
}

func hubDo(t *testing.T, addr, method, path, cookie, body string) (int, []byte, []*http.Cookie) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, "http://"+addr+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = addr
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: "agentrepo_session", Value: cookie})
	}
	if method != http.MethodGet && method != http.MethodHead {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://"+addr)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, raw, res.Cookies()
}

func waitDevice(t *testing.T, addr, cookie string, match func(deviceView) bool) deviceView {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	var last []byte
	for time.Now().Before(deadline) {
		code, raw, _ := hubDo(t, addr, http.MethodGet, "/api/hub/devices", cookie, "")
		last = raw
		if code == http.StatusOK {
			var payload struct {
				Devices []deviceView `json:"devices"`
			}
			if err := json.Unmarshal(raw, &payload); err != nil {
				t.Fatalf("devices: %v", err)
			}
			for _, device := range payload.Devices {
				if match(device) {
					return device
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("device condition not met: %s", last)
	return deviceView{}
}

type savedDevice struct {
	DeviceID string
	Token    string
	Raw      string
}

func readDeviceFile(t *testing.T, dataDir string) savedDevice {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dataDir, "runner", "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	var id struct {
		DeviceID string `json:"device_id"`
		Token    string `json:"token"`
	}
	if err := json.Unmarshal(raw, &id); err != nil {
		t.Fatal(err)
	}
	return savedDevice{DeviceID: id.DeviceID, Token: id.Token, Raw: string(raw)}
}

type sessionList struct {
	Sessions []struct {
		ID       string `json:"id"`
		Title    string `json:"title"`
		Favorite bool   `json:"favorite"`
		Hidden   bool   `json:"hidden"`
	} `json:"sessions"`
	MetadataError string `json:"metadataError"`
}

func getSessions(t *testing.T, addr string) sessionList {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/api/sessions", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = addr
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET = %d %s", res.StatusCode, body)
	}
	var listed sessionList
	if err := json.Unmarshal(body, &listed); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return listed
}

func patchSession(t *testing.T, addr, key, payload string, want int) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPatch, "http://"+addr+"/api/sessions/"+key, strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = addr
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != want {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("patch = %d %s, want %d", res.StatusCode, b, want)
	}
}

func testAssets() fstest.MapFS {
	return fstest.MapFS{"index.html": {Data: []byte("<!doctype html><title>AgentRepo</title>")}}
}

func writeCodex(t *testing.T, home, cwd string) string {
	t.Helper()
	return writeCodexSession(t, home, cwd, nativeID, "rollout-test.jsonl")
}

func writeCodexSession(t *testing.T, home, cwd, id, name string) string {
	t.Helper()
	path := filepath.Join(home, "sessions", "2026", "10", "28", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	cwdJSON, err := json.Marshal(cwd)
	if err != nil {
		t.Fatal(err)
	}
	line := `{"timestamp":"2026-10-28T09:00:00Z","type":"session_meta","payload":{"id":"` + id + `","cwd":` + string(cwdJSON) + `}}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

type fileSnap struct {
	info os.FileInfo
	sum  [32]byte
}

func snapshot(t *testing.T, path string) fileSnap {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return fileSnap{info: info, sum: sha256.Sum256(raw)}
}

type treeSnap struct {
	files map[string]fileSnap
}

func snapshotTree(t *testing.T, dir string) treeSnap {
	t.Helper()
	out := treeSnap{files: map[string]fileSnap{}}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		out.files[path] = snapshot(t, path)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.files) == 0 {
		t.Fatalf("no database files under %s", dir)
	}
	return out
}

func (s treeSnap) unchanged(t *testing.T) {
	t.Helper()
	var dir string
	for path, snap := range s.files {
		snap.unchanged(t, path)
		dir = filepath.Dir(path)
	}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if _, ok := s.files[path]; !ok {
			t.Errorf("new database file %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func (s fileSnap) unchanged(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(s.info, info) || !s.info.ModTime().Equal(info.ModTime()) || sha256.Sum256(raw) != s.sum {
		t.Fatalf("%s changed", path)
	}
}
