package httpapi

import (
	"agentrepo/internal/sessions"
	"agentrepo/internal/terminal"
	"net/http"
	"testing"
	"time"
)

func TestNewLaunchDiscoveryExcludesOldAndAmbiguousSessions(t *testing.T) {
	cwd, home := t.TempDir(), t.TempDir()
	launch := terminal.Launch{Key: "new-codex-hash", Agent: "codex", CWD: cwd, Home: home, Created: time.Now().Add(-time.Second), DiscoveryReady: true, KnownSessionIDs: []string{"old"}}
	fresh := sessions.Session{Key: "fresh-key", ID: "fresh", Agent: "codex", CWD: cwd, Home: home, Updated: time.Now()}
	old := fresh
	old.ID = "old"
	old.Key = "old-key"
	if _, ok := matchLaunchSession([]sessions.Session{old}, launch); ok {
		t.Fatal("recently written old session bound to new launch")
	}
	if got, ok := matchLaunchSession([]sessions.Session{old, fresh}, launch); !ok || got.ID != "fresh" {
		t.Fatalf("new candidate not resolved: %+v %v", got, ok)
	}
	other := fresh
	other.ID = "concurrent"
	other.Key = "concurrent-key"
	if _, ok := matchLaunchSession([]sessions.Session{fresh, other}, launch); ok {
		t.Fatal("ambiguous concurrent sessions must remain unbound")
	}
	wrongHome := fresh
	wrongHome.Home = t.TempDir()
	if _, ok := matchLaunchSession([]sessions.Session{wrongHome}, launch); ok {
		t.Fatal("bound different native home")
	}
	launch.DiscoveryReady = false
	if _, ok := matchLaunchSession([]sessions.Session{fresh}, launch); ok {
		t.Fatal("old launch without startup evidence guessed an identity")
	}
}

func TestHookBindingAndFreshActivityWin(t *testing.T) {
	cwd, home := t.TempDir(), t.TempDir()
	item := sessions.Session{Key: "claude:hook-native", ID: "hook-native", Agent: "claude", CWD: cwd, Home: home, Updated: time.Now()}
	term := &fakeTerminal{launch: terminal.Launch{
		ID: "0123456789abcdef0123456789abcdef", Key: "new-claude-hash", Agent: "claude", CWD: cwd, Home: home,
		Status: terminal.StatusRunning, Created: time.Now().Add(-time.Minute).UTC(),
		NativeSessionID: "hook-native", Activity: "awaiting_approval", ActivityUpdatedAt: time.Now().UTC(),
	}}
	// Discovery still returns an older, unrelated answer; the hook must win.
	s := &Server{
		Sessions:     fakeDirectory{items: []sessions.Session{item}},
		Terminal:     term,
		Activity:     fakeActivity{state: sessions.TurnIdle},
		AllowedHosts: Hosts("7433"),
	}
	launches := s.bindLaunches(nil, s.Terminal.States())
	if launches[0].Key != item.Key {
		t.Fatalf("hook-reported session was not bound: %+v", launches[0])
	}
	if launches[0].Activity != "awaiting_approval" {
		t.Fatalf("fresh hook activity was overwritten by inference: %+v", launches[0])
	}

	// A stale hook report must fall back to transcript inference, otherwise a
	// removed hook would leave the launch stuck as waiting forever.
	term.launch.ActivityUpdatedAt = time.Now().Add(-time.Minute)
	launches = s.bindLaunches(nil, s.Terminal.States())
	if launches[0].Activity != string(sessions.TurnIdle) {
		t.Fatalf("stale hook activity was trusted: %+v", launches[0])
	}
}

func TestManagedInputRejectsMismatchedConversation(t *testing.T) {
	s, stub := inputTestServer(t, sessions.TurnIdle)
	w := serve(t, s, "POST", "/api/launches/0123456789abcdef0123456789abcdef/input", "127.0.0.1:7433", "", "", "application/json", `{"id":"identity-fence","kind":"prompt","text":"hello","sessionKey":"claude:another-session"}`)
	if w.Code != http.StatusConflict || len(stub.received()) != 0 {
		t.Fatalf("cross-session input accepted: %d %s", w.Code, w.Body.String())
	}
}
