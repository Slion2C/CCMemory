package proxysplit

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fakeSystem struct {
	state      SystemProxyState
	running    []string
	infos      map[Client]ClientInfo
	setBypass  [][]string
	failSet    bool
	readErr    error
	runningErr error
}

func (f *fakeSystem) ProxyState() (SystemProxyState, error) {
	if f.readErr != nil {
		return SystemProxyState{}, f.readErr
	}
	return f.state, nil
}

func (f *fakeSystem) SetBypass(entries []string) error {
	if f.failSet {
		return errors.New("registry write denied")
	}
	f.setBypass = append(f.setBypass, entries)
	f.state.Bypass = entries
	f.state.BypassPresent = true
	return nil
}

func (f *fakeSystem) RunningProcesses() ([]string, error) {
	if f.runningErr != nil {
		return nil, f.runningErr
	}
	return f.running, nil
}

func (f *fakeSystem) ClientInfo(client Client) ClientInfo { return f.infos[client] }

func newFlClashFixture(t *testing.T) (*Service, *fakeSystem, string) {
	t.Helper()
	directory := t.TempDir()
	config := filepath.Join(directory, "shared_preferences.json")
	if err := os.WriteFile(config, readSample(t, "flclash-shared-prefs.json"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	system := &fakeSystem{
		state: SystemProxyState{
			Enabled:       true,
			Server:        "127.0.0.1:7890",
			Bypass:        []string{"localhost", "127.*"},
			BypassPresent: true,
			OwningClient:  string(ClientFlClash),
		},
		running: []string{"FlClash.exe", "FlClashCore.exe"},
		infos: map[Client]ClientInfo{
			ClientFlClash: {
				Installed:    true,
				ConfigPath:   config,
				ExePath:      "D:\\FlClash\\FlClash.exe",
				Version:      "0.9.3",
				ProcessNames: []string{"FlClash.exe", "FlClashCore.exe"},
			},
		},
	}
	return New(system, filepath.Join(directory, "ops")), system, config
}

func TestDescribeReportsReadyClient(t *testing.T) {
	service, _, _ := newFlClashFixture(t)
	detection, err := service.DescribeClient(ClientFlClash)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	if detection.Status != StatusReady || detection.Mode != ModeSystemProxy || !detection.Running {
		t.Fatalf("detection = %+v", detection)
	}
	if strings.Join(detection.Pending, ",") != DomainSuffix {
		t.Fatalf("pending = %v", detection.Pending)
	}
	if detection.Revision == "" {
		t.Fatal("revision is empty")
	}
}

func TestApplyAddsEntryAndRecordsUndo(t *testing.T) {
	service, system, config := newFlClashFixture(t)
	detection, err := service.DescribeClient(ClientFlClash)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	outcome, err := service.Apply(ClientFlClash, detection.Revision)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if outcome.State != OutcomeApplied || outcome.OperationID == "" {
		t.Fatalf("outcome = %+v", outcome)
	}
	raw, err := os.ReadFile(config)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	bypass, err := decodeFlClashBypass(raw)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !containsEntry(bypass, DomainSuffix) {
		t.Fatalf("bypass = %v", bypass)
	}
	if len(system.setBypass) != 1 || !containsEntry(system.setBypass[0], DomainSuffix) {
		t.Fatalf("system bypass not updated: %v", system.setBypass)
	}
	backup := filepath.Join(service.OperationRoot(), outcome.OperationID, "config.before")
	if _, err := os.Stat(backup); err != nil {
		t.Fatalf("backup missing: %v", err)
	}
	if latest := service.latestOperation(ClientFlClash); latest != outcome.OperationID {
		t.Fatalf("latest operation = %q", latest)
	}
}

func TestApplyTwiceReportsAlready(t *testing.T) {
	service, _, _ := newFlClashFixture(t)
	detection, err := service.DescribeClient(ClientFlClash)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	if _, err := service.Apply(ClientFlClash, detection.Revision); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	second, err := service.DescribeClient(ClientFlClash)
	if err != nil {
		t.Fatalf("describe again: %v", err)
	}
	outcome, err := service.Apply(ClientFlClash, second.Revision)
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if outcome.State != OutcomeAlready {
		t.Fatalf("outcome = %+v, want already", outcome)
	}
	if len(second.Pending) != 0 {
		t.Fatalf("pending after apply = %v", second.Pending)
	}
}

func TestApplyRejectsStaleRevision(t *testing.T) {
	service, _, config := newFlClashFixture(t)
	detection, err := service.DescribeClient(ClientFlClash)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	// Simulate the user editing the file between detection and apply.
	if err := os.WriteFile(config, append(readSample(t, "flclash-shared-prefs.json"), '\n'), 0o600); err != nil {
		t.Fatalf("edit: %v", err)
	}
	if _, err := service.Apply(ClientFlClash, detection.Revision); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("err = %v, want ErrStaleRevision", err)
	}
}

func TestApplyReportsManualForNonReadyStates(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*fakeSystem, string)
		reason string
	}{
		{
			name:   "not running",
			mutate: func(system *fakeSystem, _ string) { system.running = nil },
			reason: "未运行",
		},
		{
			name:   "pac",
			mutate: func(system *fakeSystem, _ string) { system.state.AutoConfig = "http://127.0.0.1:7890/pac" },
			reason: "PAC",
		},
		{
			name: "tun",
			mutate: func(_ *fakeSystem, config string) {
				tun := []byte(`{"flutter.config":"{\"networkProps\":{\"systemProxy\":true,\"bypassDomain\":[]},\"patchClashConfig\":{\"tun\":{\"enable\":true}}}"}`)
				_ = os.WriteFile(config, tun, 0o600)
			},
			reason: "TUN",
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			service, system, config := newFlClashFixture(t)
			test.mutate(system, config)
			detection, err := service.DescribeClient(ClientFlClash)
			if err != nil {
				t.Fatalf("describe: %v", err)
			}
			if detection.Status != StatusManual {
				t.Fatalf("status = %s, want manual", detection.Status)
			}
			if !strings.Contains(detection.Reason, test.reason) {
				t.Fatalf("reason = %q, want to mention %s", detection.Reason, test.reason)
			}
			if len(detection.ManualSteps) == 0 {
				t.Fatal("manual status must carry concrete steps")
			}
			outcome, err := service.Apply(ClientFlClash, detection.Revision)
			if err != nil {
				t.Fatalf("apply: %v", err)
			}
			if outcome.State != OutcomeManual {
				t.Fatalf("outcome = %+v, want manual", outcome)
			}
		})
	}
}

func TestRollbackRestoresOriginalBytesAndBypass(t *testing.T) {
	service, system, config := newFlClashFixture(t)
	original, err := os.ReadFile(config)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	detection, _ := service.DescribeClient(ClientFlClash)
	outcome, err := service.Apply(ClientFlClash, detection.Revision)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	restored, err := service.Rollback(ClientFlClash, outcome.OperationID)
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if restored.State != OutcomeRestored {
		t.Fatalf("rollback outcome = %+v", restored)
	}
	current, err := os.ReadFile(config)
	if err != nil {
		t.Fatalf("read after rollback: %v", err)
	}
	if Fingerprint(current) != Fingerprint(original) {
		t.Fatal("rollback did not restore the original bytes")
	}
	if containsEntry(system.state.Bypass, DomainSuffix) {
		t.Fatalf("bypass not restored: %v", system.state.Bypass)
	}
}

func TestRollbackRefusesWhenFileChangedAfterApply(t *testing.T) {
	service, _, config := newFlClashFixture(t)
	detection, _ := service.DescribeClient(ClientFlClash)
	outcome, err := service.Apply(ClientFlClash, detection.Revision)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if err := os.WriteFile(config, []byte(`{"flutter.config":"{\"networkProps\":{\"bypassDomain\":[\"edited\"]}}"}`), 0o600); err != nil {
		t.Fatalf("edit: %v", err)
	}
	conflict, err := service.Rollback(ClientFlClash, outcome.OperationID)
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if conflict.State != OutcomeConflict {
		t.Fatalf("outcome = %+v, want conflict", conflict)
	}
	if len(conflict.Hints) == 0 {
		t.Fatal("conflict must say where the backup lives")
	}
	if _, err := os.Stat(filepath.Join(service.OperationRoot(), outcome.OperationID, "config.before")); err != nil {
		t.Fatalf("backup must be kept: %v", err)
	}
}

func TestRollbackRejectsUnknownOperation(t *testing.T) {
	service, _, _ := newFlClashFixture(t)
	outcome, err := service.Rollback(ClientFlClash, "does-not-exist")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if outcome.State != OutcomeFailed {
		t.Fatalf("outcome = %+v", outcome)
	}
	pathOutcome, err := service.Rollback(ClientFlClash, `..\..\etc`)
	if err != nil {
		t.Fatalf("rollback path: %v", err)
	}
	if pathOutcome.State != OutcomeFailed {
		t.Fatalf("path traversal was not refused: %+v", pathOutcome)
	}
}

func TestApplyKeepsConfigWhenWriteFails(t *testing.T) {
	service, _, config := newFlClashFixture(t)
	detection, _ := service.DescribeClient(ClientFlClash)
	before, err := os.ReadFile(config)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	// On Windows Chmod toggles the read-only attribute, which makes the atomic
	// rename fail. Where that is not enforceable the test is inconclusive.
	if err := os.Chmod(config, 0o444); err != nil {
		t.Skipf("cannot make the config read-only: %v", err)
	}
	defer func() { _ = os.Chmod(config, 0o600) }()

	outcome, err := service.Apply(ClientFlClash, detection.Revision)
	if err != nil {
		t.Fatalf("apply returned an error instead of an outcome: %v", err)
	}
	if outcome.State != OutcomeFailed {
		t.Skipf("write was not blocked on this platform: %+v", outcome)
	}
	after, err := os.ReadFile(config)
	if err != nil {
		t.Fatalf("read after failure: %v", err)
	}
	if Fingerprint(after) != Fingerprint(before) {
		t.Fatal("a failed write changed the configuration")
	}
}

func TestConflictWhenTwoClientsRun(t *testing.T) {
	service, system, _ := newFlClashFixture(t)
	vergeConfig := filepath.Join(t.TempDir(), "verge.yaml")
	if err := os.WriteFile(vergeConfig, readSample(t, "verge-sample.yaml"), 0o600); err != nil {
		t.Fatalf("write verge: %v", err)
	}
	system.running = append(system.running, "clash-verge.exe")
	system.infos[ClientClashVerge] = ClientInfo{
		Installed:    true,
		ConfigPath:   vergeConfig,
		Version:      "2.0.0",
		ProcessNames: []string{"clash-verge.exe"},
	}
	snapshot, err := service.Describe()
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	if snapshot.SystemProxy.Conflict == "" {
		t.Fatal("two running clients must be reported as a conflict")
	}
	for _, detection := range snapshot.Clients {
		if detection.Status != StatusManual {
			t.Fatalf("%s status = %s, want manual", detection.Client, detection.Status)
		}
	}
}

func TestClashVergeIsManualUntilVersionVerified(t *testing.T) {
	service, system, _ := newFlClashFixture(t)
	vergeConfig := filepath.Join(t.TempDir(), "verge.yaml")
	if err := os.WriteFile(vergeConfig, readSample(t, "verge-sample.yaml"), 0o600); err != nil {
		t.Fatalf("write verge: %v", err)
	}
	system.running = []string{"clash-verge.exe"}
	// The registry must point at Clash Verge Rev's port, otherwise the feature
	// correctly declines to rewrite another client's bypass list.
	system.state.Server = "127.0.0.1:7897"
	system.state.OwningClient = string(ClientClashVerge)
	system.infos[ClientClashVerge] = ClientInfo{
		Installed:    true,
		ConfigPath:   vergeConfig,
		Version:      "2.0.0",
		ProcessNames: []string{"clash-verge.exe"},
	}
	detection, err := service.DescribeClient(ClientClashVerge)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	if detection.Status != StatusManual || !strings.Contains(detection.Reason, "尚未完成实机验证") {
		t.Fatalf("detection = %+v", detection)
	}

	saved := VerifiedVergeVersions
	VerifiedVergeVersions = map[string]bool{"2.0.0": true}
	defer func() { VerifiedVergeVersions = saved }()
	verified, err := service.DescribeClient(ClientClashVerge)
	if err != nil {
		t.Fatalf("describe verified: %v", err)
	}
	if verified.Status != StatusReady {
		t.Fatalf("verified status = %s, want ready", verified.Status)
	}
	outcome, err := service.Apply(ClientClashVerge, verified.Revision)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if outcome.State != OutcomeApplied {
		t.Fatalf("outcome = %+v", outcome)
	}
	raw, err := os.ReadFile(vergeConfig)
	if err != nil {
		t.Fatalf("read verge: %v", err)
	}
	document := ParseVerge(raw)
	if !containsEntry(document.EffectiveBypass(), DomainSuffix) {
		t.Fatalf("verge bypass = %v", document.EffectiveBypass())
	}
}
