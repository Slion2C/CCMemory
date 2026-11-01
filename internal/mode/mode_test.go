package mode

import (
	"context"
	"crypto/sha256"
	"encoding/json"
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

	"agentrepo/internal/model"
	"agentrepo/internal/repository/local"
	"agentrepo/internal/service/hub"
)

const nativeID = "11111111-1111-4111-8111-111111111111"

func TestLocalHubAndRunnerStartAndStop(t *testing.T) {
	for _, kind := range []Kind{Local, Hub, Runner} {
		t.Run(string(kind), func(t *testing.T) {
			data := t.TempDir()
			ctx, cancel := context.WithCancel(context.Background())
			proc := start(t, ctx, Config{
				Kind:       kind,
				Port:       0,
				DataDir:    data,
				CodexHome:  t.TempDir(),
				ClaudeHome: t.TempDir(),
				Assets:     testAssets(),
			})
			if proc.info.Kind != kind {
				t.Fatalf("kind = %s", proc.info.Kind)
			}
			if kind == Runner {
				if proc.info.Addr != "" {
					t.Fatalf("runner must not listen, addr = %s", proc.info.Addr)
				}
				if _, err := os.Stat(hub.DatabasePath(data)); !os.IsNotExist(err) {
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
		DataDir: t.TempDir(),
		HubURL:  "http://" + ln.Addr().String() + "/pair",
	})
	time.Sleep(100 * time.Millisecond)
	cancel()
	proc.wait(t)
	if hits.Load() != 0 {
		t.Fatalf("runner dialed the hub %d times", hits.Load())
	}
}

func TestRunnerRejectsBadHubURL(t *testing.T) {
	err := Run(context.Background(), Config{Kind: Runner, DataDir: t.TempDir(), HubURL: "not a url"})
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
	key := local.Key("codex", nativeID)
	meta := filepath.Join(data, "metadata.json")
	original := []byte("{\"" + key + "\":{\"title\":\"来自旧文件\",\"favorite\":true,\"hidden\":false}}\n")
	if err := os.WriteFile(meta, original, 0o600); err != nil {
		t.Fatal(err)
	}
	metaBefore := snapshot(t, meta)

	ctx, cancel := context.WithCancel(context.Background())
	proc := start(t, ctx, Config{
		Kind: Local, Port: 0, DataDir: data, CodexHome: home, Assets: testAssets(),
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
	hubProc := start(t, ctx, Config{Kind: Hub, Port: 0, DataDir: data, Assets: testAssets()})
	listed = getSessions(t, hubProc.info.Addr)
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
		Kind: Local, Port: 0, DataDir: data, CodexHome: home, Assets: testAssets(),
	})
	seeded := getSessions(t, localProc.info.Addr)
	if len(seeded.Sessions) != 1 || seeded.Sessions[0].ID != nativeID {
		t.Fatalf("seed list = %+v", seeded)
	}
	cancel()
	localProc.wait(t)

	ctx, cancel = context.WithCancel(context.Background())
	hubProc := start(t, ctx, Config{Kind: Hub, Port: 0, DataDir: data, Assets: testAssets()})
	defer cancel()
	before := getSessions(t, hubProc.info.Addr)
	if len(before.Sessions) != 1 || before.Sessions[0].ID != nativeID {
		t.Fatalf("hub list before = %+v", before)
	}
	dbBefore := snapshotTree(t, filepath.Dir(hub.DatabasePath(data)))

	err := Run(context.Background(), Config{
		Kind:      Local,
		Port:      0,
		DataDir:   data,
		CodexHome: t.TempDir(),
		Assets:    testAssets(),
	})
	if err == nil || !strings.Contains(err.Error(), "已被另一个 AgentRepo 服务占用") {
		t.Fatalf("local must fail while hub holds the lock, err = %v", err)
	}
	dbBefore.unchanged(t)
	after := getSessions(t, hubProc.info.Addr)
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
			Kind:            Local,
			Port:            0,
			DataDir:         data,
			CodexHome:       home,
			ClaudeHome:      t.TempDir(),
			Assets:          testAssets(),
			RefreshInterval: 20 * time.Millisecond,
			BeforePersist: func(items []model.Session) {
				for _, item := range items {
					if item.ID != secondID {
						continue
					}
					once.Do(func() { close(started) })
					<-release
					return
				}
			},
			Ready: func(Info) { close(ready) },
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

	svc, err := hub.OpenHub(data)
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
		Kind: Local, Port: 0, DataDir: data, CodexHome: home, Assets: testAssets(),
	})
	listed := getSessions(t, proc.info.Addr)
	if len(listed.Sessions) != 1 || !strings.Contains(listed.MetadataError, "损坏") {
		t.Fatalf("banner missing: %+v", listed)
	}
	patchSession(t, proc.info.Addr, local.Key("codex", nativeID), `{"title":"不应写入"}`, http.StatusConflict)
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
	select {
	case err := <-p.err:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown timed out")
	}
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
