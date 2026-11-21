package hubctl

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestValidate(t *testing.T) {
	localDir := t.TempDir()
	cases := []struct {
		name string
		spec Spec
		want string
	}{
		{"port range", Spec{Port: 80, DataDir: filepath.Join(localDir, "hub"), Password: "password1"}, "端口"},
		{"local port", Spec{Port: 7433, DataDir: filepath.Join(localDir, "hub"), Password: "password1"}, "Local"},
		{"relative dir", Spec{Port: 7434, DataDir: "hub", Password: "password1"}, "绝对路径"},
		{"same dir", Spec{Port: 7434, DataDir: localDir, Password: "password1"}, "不能与"},
		{"inside local dir", Spec{Port: 7434, DataDir: filepath.Join(localDir, "hub"), Password: "password1"}, "内部"},
		{"short password", Spec{Port: 7434, DataDir: filepath.Join(filepath.Dir(localDir), "hub"), Password: "short"}, "8"},
		{"empty password", Spec{Port: 7434, DataDir: filepath.Join(filepath.Dir(localDir), "hub"), Password: "   "}, "口令"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if err := Validate(test.spec, 7433, localDir); err == nil {
				t.Fatalf("expected error containing %q", test.want)
			}
		})
	}
	t.Run("valid", func(t *testing.T) {
		err := Validate(Spec{Port: 7434, DataDir: filepath.Join(filepath.Dir(localDir), "hub"), Password: "password1"}, 7433, localDir)
		if err != nil {
			t.Fatalf("valid spec rejected: %v", err)
		}
	})
}

type fakeChild struct {
	done chan struct{}
	once sync.Once
}

func newFakeChild() *fakeChild { return &fakeChild{done: make(chan struct{})} }

func (c *fakeChild) Wait() error {
	<-c.done
	return nil
}

func (c *fakeChild) Done() <-chan struct{} { return c.done }

func (c *fakeChild) Terminate(context.Context) error {
	c.once.Do(func() { close(c.done) })
	return nil
}

func testManager(t *testing.T, spawn Spawner, probe Prober) *Manager {
	t.Helper()
	dir := t.TempDir()
	manager, err := New(Options{
		Self:         "self",
		LocalPort:    7433,
		LocalDataDir: filepath.Join(dir, "local"),
		LogDir:       filepath.Join(dir, "local", "logs"),
		ReadyTimeout: 200 * time.Millisecond,
		Spawn:        spawn,
		Probe:        probe,
	})
	if err != nil {
		t.Fatal(err)
	}
	return manager
}

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	return port
}

func TestHubEnvironmentStripsTransportSettings(t *testing.T) {
	for name, value := range map[string]string{
		"AGENTREPO_PUBLIC_ORIGIN":         "https://inherited.example",
		"AGENTREPO_LISTEN_HOST":           "0.0.0.0",
		"AGENTREPO_TLS_CERT":              "/inherited/cert.pem",
		"AGENTREPO_TLS_KEY":               "/inherited/key.pem",
		"AGENTREPO_TRUST_SAME_HOST_PROXY": "true",
		"AGENTREPO_TRUST_TAILSCALE_SERVE": "true",
	} {
		t.Setenv(name, value)
	}
	env := hubEnvironment("child-password")
	joined := strings.Join(env, "\n")
	for _, name := range []string{
		"AGENTREPO_PUBLIC_ORIGIN",
		"AGENTREPO_LISTEN_HOST",
		"AGENTREPO_TLS_CERT",
		"AGENTREPO_TLS_KEY",
		"AGENTREPO_TRUST_SAME_HOST_PROXY",
		"AGENTREPO_TRUST_TAILSCALE_SERVE",
	} {
		if strings.Contains(joined, name+"=") {
			t.Fatalf("launcher leaked %s to the child Hub", name)
		}
	}
	if !strings.Contains(joined, "AGENTREPO_ADMIN_PASSWORD=child-password") {
		t.Fatal("launcher did not inject the child password")
	}
}

func TestStartStopWithFakeChild(t *testing.T) {
	child := newFakeChild()
	var spawned Spec
	manager := testManager(t, func(spec Spec, _ *os.File) (Child, error) {
		spawned = spec
		return child, nil
	}, func(context.Context, int) error { return nil })

	port := freePort(t)
	dataDir := filepath.Join(filepath.Dir(manager.opts.LocalDataDir), "hub")
	status, err := manager.Start(context.Background(), Spec{Port: port, DataDir: dataDir, Password: "password1"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if status.State != StateRunning || status.Port != port || status.URL == "" {
		t.Fatalf("status = %+v", status)
	}
	if spawned.Password != "password1" {
		t.Fatalf("spawned spec = %+v", spawned)
	}
	if _, err := manager.Start(context.Background(), Spec{Port: port + 1, DataDir: dataDir, Password: "password1"}); !errors.Is(err, ErrBusy) {
		t.Fatalf("second start = %v", err)
	}

	stopped, err := manager.Stop(context.Background())
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if stopped.State != StateStopped {
		t.Fatalf("stopped = %+v", stopped)
	}
}

func TestStartTimesOutAndFails(t *testing.T) {
	child := newFakeChild()
	manager := testManager(t, func(Spec, *os.File) (Child, error) {
		return child, nil
	}, func(context.Context, int) error { return errors.New("not ready") })

	dataDir := filepath.Join(filepath.Dir(manager.opts.LocalDataDir), "hub")
	status, err := manager.Start(context.Background(), Spec{Port: freePort(t), DataDir: dataDir, Password: "password1"})
	if err == nil || status.State != StateFailed {
		t.Fatalf("expected failed start: status=%+v err=%v", status, err)
	}
}

func TestStartRejectsBusyPort(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	manager := testManager(t, func(Spec, *os.File) (Child, error) {
		t.Fatal("spawn must not be called for a busy port")
		return nil, nil
	}, func(context.Context, int) error {
		return errors.New("not an AgentRepo Hub")
	})

	localDir := manager.opts.LocalDataDir
	status, err := manager.Start(context.Background(), Spec{Port: port, DataDir: filepath.Join(filepath.Dir(localDir), "hub"), Password: "password1"})
	if !errors.Is(err, ErrPortInUse) || status.State != StateFailed {
		t.Fatalf("status=%+v err=%v", status, err)
	}
}

func TestRemembersLastSuccessfulLocationWithoutPassword(t *testing.T) {
	child := newFakeChild()
	var spawned Spec
	manager := testManager(t, func(spec Spec, _ *os.File) (Child, error) {
		spawned = spec
		return child, nil
	}, func(context.Context, int) error { return nil })
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	dataDir := filepath.Join(filepath.Dir(manager.opts.LocalDataDir), "remembered-hub")
	if _, err := manager.Start(context.Background(), Spec{Port: port, DataDir: dataDir, Password: "password1"}); err != nil {
		t.Fatalf("start: %v", err)
	}
	if spawned.Port != port {
		t.Fatalf("spawned = %+v", spawned)
	}
	raw, err := os.ReadFile(filepath.Join(manager.opts.LocalDataDir, "hub-launcher.json"))
	if err != nil {
		t.Fatalf("read remembered: %v", err)
	}
	if strings.Contains(string(raw), "password1") {
		t.Fatalf("remembered file leaked the password: %s", raw)
	}
	if _, err := manager.Stop(context.Background()); err != nil {
		t.Fatalf("stop: %v", err)
	}
	next, err := New(manager.opts)
	if err != nil {
		t.Fatal(err)
	}
	rememberedPort, rememberedDir := next.Defaults()
	if rememberedPort != port || rememberedDir != filepath.Clean(dataDir) {
		t.Fatalf("defaults = %d %s", rememberedPort, rememberedDir)
	}
}

func TestAdoptsAndReleasesExternalHub(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	probeOK := true
	manager := testManager(t, func(Spec, *os.File) (Child, error) {
		t.Fatal("spawn must not run when an external Hub is detected")
		return nil, nil
	}, func(context.Context, int) error {
		if probeOK {
			return nil
		}
		return errors.New("down")
	})
	status, err := manager.Start(context.Background(), Spec{
		Port:     port,
		DataDir:  filepath.Join(filepath.Dir(manager.opts.LocalDataDir), "external-hub"),
		Password: "password1",
	})
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if status.State != StateRunning || !status.External {
		t.Fatalf("status = %+v", status)
	}
	manager.opts.TerminateExternal = func(context.Context, int) error {
		probeOK = false
		return nil
	}
	stopped, err := manager.Stop(context.Background())
	if err != nil {
		t.Fatalf("stop external: %v", err)
	}
	if stopped.State != StateStopped || stopped.External || stopped.Port != 0 {
		t.Fatalf("after stop = %+v", stopped)
	}
}

func TestDefaultsStayNextToLocalData(t *testing.T) {
	manager := testManager(t, func(Spec, *os.File) (Child, error) { return newFakeChild(), nil }, func(context.Context, int) error { return nil })
	port, dir := manager.Defaults()
	if port == 7433 || port < 1024 || port > 65535 {
		t.Fatalf("default port = %d", port)
	}
	if filepath.Dir(dir) != filepath.Dir(manager.opts.LocalDataDir) {
		t.Fatalf("default dir = %s", dir)
	}
}
