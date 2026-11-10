package worker

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agentrepo/internal/platform/datalock"
	terminal "agentrepo/internal/terminal"
	records "agentrepo/internal/terminal/internal/records"

	"github.com/gofrs/flock"
)

// Ticket #12 test key: a real catalog key is sha256(agent + ":" + id) hex, but
// the lock machinery only needs a stable, file-name-safe string.
const lockTestKey = "abcdefabcdefabcdefabcdefabcdefab"

func mustNewManager(t *testing.T, dir string) *terminal.Manager {
	t.Helper()
	manager, err := newManagerForTest(dir)
	if err != nil {
		t.Fatalf("newManagerForTest(%s): %v", dir, err)
	}
	return manager
}

func lockPathForTest(dir, key string) string {
	return filepath.Join(dir, "launches", key+".lock")
}

func launchSpecPath(dir, id string) string {
	return filepath.Join(dir, "launches", id+".json")
}

func writeLaunchState(t *testing.T, specPath string, state terminal.State) {
	t.Helper()
	if state.Created.IsZero() {
		state.Created = time.Now().UTC()
	}
	state.Updated = time.Now().UTC()
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(records.StatePathFor(specPath), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// holdKeyLock simulates a live worker: it holds the per-session lock until the
// returned release function is called.
func holdKeyLock(t *testing.T, dir, key string) func() {
	t.Helper()
	lock := flock.New(lockPathForTest(dir, key))
	ok, err := lock.TryLock()
	if err != nil || !ok {
		t.Fatalf("hold session lock: ok=%v err=%v", ok, err)
	}
	return func() {
		_ = lock.Unlock()
		_ = lock.Close()
	}
}

func keyLockHeld(t *testing.T, dir, key string) bool {
	t.Helper()
	lock := flock.New(lockPathForTest(dir, key))
	ok, err := lock.TryLock()
	if err != nil {
		t.Fatalf("probe session lock: %v", err)
	}
	if !ok {
		return true
	}
	_ = lock.Unlock()
	_ = lock.Close()
	return false
}

func findLaunch(t *testing.T, launches []terminal.Launch, id string) terminal.Launch {
	t.Helper()
	for _, launch := range launches {
		if launch.ID == id {
			return launch
		}
	}
	t.Fatalf("launch %q not in %+v", id, launches)
	return terminal.Launch{}
}

// TestLaunchReservesSessionForExactlyOneWorker is the ticket #12 race proof:
// twenty concurrent opens of one session may create exactly one worker; every
// loser is a readable 409 carrying the winner's launch ID.
func TestLaunchReservesSessionForExactlyOneWorker(t *testing.T) {
	dir := t.TempDir()
	manager := mustNewManager(t, dir)
	cwd := t.TempDir()
	home := t.TempDir()
	manager.Executables["codex"] = selfExecutable(t)
	var opens int32
	manager.Open = func(string, string) error {
		atomic.AddInt32(&opens, 1)
		return nil
	}

	const calls = 20
	launches := make([]terminal.Launch, calls)
	errs := make([]error, calls)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < calls; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			<-start
			launches[index], errs[index] = manager.Launch(lockTestKey, "codex", testSessionID, cwd, home)
		}(i)
	}
	close(start)
	wg.Wait()

	var winner terminal.Launch
	successes, conflicts := 0, 0
	for i := range launches {
		if errs[i] == nil {
			successes++
			winner = launches[i]
			continue
		}
		message, ok := terminal.UserMessage(errs[i])
		if !ok || message == "" {
			t.Fatalf("conflict %d is not user-facing: %v", i, errs[i])
		}
		if !strings.Contains(message, "已在") {
			t.Fatalf("conflict message is not readable: %q", message)
		}
		id, status, ok := terminal.ConflictDetails(errs[i])
		if !ok || id == "" || status != terminal.StatusOpening {
			t.Fatalf("conflict %d lacks launch details: id=%q status=%q ok=%v", i, id, status, ok)
		}
		conflicts++
	}
	if successes != 1 || conflicts != calls-1 {
		t.Fatalf("successes=%d conflicts=%d", successes, conflicts)
	}
	if winner.ID == "" {
		t.Fatal("winner has no launch ID")
	}
	for i, err := range errs {
		if err == nil {
			continue
		}
		if id, _, _ := terminal.ConflictDetails(err); id != winner.ID {
			t.Fatalf("conflict %d reports launch %q, want %q", i, id, winner.ID)
		}
	}

	if got := atomic.LoadInt32(&opens); got != 1 {
		t.Fatalf("worker opens = %d, want 1", got)
	}
	specs, err := filepath.Glob(filepath.Join(dir, "launches", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(specs) != 1 {
		t.Fatalf("launch specs = %v, want exactly one", specs)
	}
	reserves, err := filepath.Glob(filepath.Join(dir, "launches", "*.reserve"))
	if err != nil {
		t.Fatal(err)
	}
	if len(reserves) != 1 {
		t.Fatalf("reservations = %v, want exactly one", reserves)
	}

	// A later click while that launch still exists gets the same launch ID.
	_, err = manager.Launch(lockTestKey, "codex", testSessionID, cwd, home)
	if id, status, ok := terminal.ConflictDetails(err); !ok || id != winner.ID || status != terminal.StatusOpening {
		t.Fatalf("sequential duplicate open = %v (id=%q status=%q)", err, id, status)
	}
}

// TestLaunchReclaimsOnlyTerminalReservations proves the reservation does not
// wedge a session after its worker reported exited/failed.
func TestLaunchReclaimsOnlyTerminalReservations(t *testing.T) {
	dir := t.TempDir()
	manager := mustNewManager(t, dir)
	cwd := t.TempDir()
	home := t.TempDir()
	manager.Executables["codex"] = selfExecutable(t)
	manager.Open = func(string, string) error { return nil }

	first, err := manager.Launch(lockTestKey, "codex", testSessionID, cwd, home)
	if err != nil {
		t.Fatal(err)
	}
	writeLaunchState(t, launchSpecPath(dir, first.ID), terminal.State{
		ID: first.ID, Key: lockTestKey, Agent: "codex", CWD: cwd,
		Status: terminal.StatusExited, Created: first.Created,
	})

	second, err := manager.Launch(lockTestKey, "codex", testSessionID, cwd, home)
	if err != nil {
		t.Fatalf("open after exited was blocked: %v", err)
	}
	if second.ID == first.ID || second.Status != terminal.StatusOpening {
		t.Fatalf("second launch = %+v", second)
	}
	specs, _ := filepath.Glob(filepath.Join(dir, "launches", "*.json"))
	if len(specs) != 2 {
		t.Fatalf("specs = %v, want two launch records", specs)
	}
}

// TestWorkerHoldsSessionLockForItsLifetime pins the ownership rule: the worker
// (not the service) holds the per-session lock for the entire PTY lifetime, so
// a second worker is refused, and the service never releases the live lock.
func TestWorkerHoldsSessionLockForItsLifetime(t *testing.T) {
	if testing.Short() {
		t.Skip("PTY subprocess integration")
	}
	dir := t.TempDir()
	cwd := t.TempDir()
	t.Setenv("AGENTREPO_FAKE_AGENT", "hold")
	t.Setenv("AGENTREPO_WORKER_STDIO", "")

	firstID := strings.Repeat("a", 32)
	firstPath := writeLaunchSpec(t, dir, terminal.Spec{
		ID: firstID, Key: lockTestKey, Agent: "codex", SessionID: testSessionID,
		CWD: cwd, Home: t.TempDir(), Executable: selfExecutable(t),
		Args: []string{"-test.run=^TestFakeAgentProcess$"},
	})

	inReader, inWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer inWriter.Close()
	done := make(chan error, 1)
	go func() { done <- runWithIO(firstPath, inReader, &lockedBuffer{}) }()

	waitForStatus(t, firstPath, terminal.StatusRunning)
	if !keyLockHeld(t, dir, lockTestKey) {
		t.Fatal("the running worker does not hold the per-session lock")
	}

	// The service registry must report the live launch as running, never
	// unknown, and must not have released the worker's lock.
	manager := mustNewManager(t, dir)
	live := findLaunch(t, manager.States(), firstID)
	if live.Status != terminal.StatusRunning {
		t.Fatalf("live launch status = %q", live.Status)
	}
	if !keyLockHeld(t, dir, lockTestKey) {
		t.Fatal("reading the registry released the worker's session lock")
	}

	// A second worker for the same session must refuse to start.
	secondID := strings.Repeat("b", 32)
	secondPath := writeLaunchSpec(t, dir, terminal.Spec{
		ID: secondID, Key: lockTestKey, Agent: "codex", SessionID: testSessionID,
		CWD: cwd, Home: t.TempDir(), Executable: selfExecutable(t),
		Args: []string{"-test.run=^TestFakeAgentProcess$"},
	})
	err = runWithIO(secondPath, strings.NewReader(""), &lockedBuffer{})
	if err == nil || !strings.Contains(err.Error(), "已有") {
		t.Fatalf("second worker error = %v", err)
	}
	second, ok := readLaunchState(t, secondPath)
	if !ok || second.Status != terminal.StatusFailed {
		t.Fatalf("second worker state = %+v (present %v)", second, ok)
	}

	// Acknowledging a different, stale launch must not touch this live worker:
	// it still holds its session lock and keeps reporting running.
	staleKey := strings.Repeat("b1", 16)
	staleID := strings.Repeat("b2", 16)
	stalePath := writeLaunchSpec(t, dir, terminal.Spec{
		ID: staleID, Key: staleKey, Agent: "codex", SessionID: testSessionID,
		CWD: cwd, Home: t.TempDir(), Executable: selfExecutable(t), Created: time.Now().UTC(),
	})
	writeLaunchState(t, stalePath, terminal.State{
		ID: staleID, Key: staleKey, Agent: "codex", CWD: cwd,
		Status: terminal.StatusRunning, Created: time.Now().UTC(),
	})
	if got := findLaunch(t, manager.States(), staleID).Status; got != terminal.StatusUnknown {
		t.Fatalf("stale launch = %q, want unknown", got)
	}
	if err := manager.Acknowledge(staleID); err != nil {
		t.Fatalf("acknowledge stale launch: %v", err)
	}
	if !keyLockHeld(t, dir, lockTestKey) {
		t.Fatal("acknowledging a stale launch released the live worker's lock")
	}
	if state, _ := readLaunchState(t, firstPath); state.Status != terminal.StatusRunning {
		t.Fatalf("acknowledging a stale launch changed the live state: %+v", state)
	}

	if _, err := inWriter.Write([]byte("quit\r")); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("first worker: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("first worker did not exit")
	}
	deadline := time.Now().Add(5 * time.Second)
	for keyLockHeld(t, dir, lockTestKey) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if keyLockHeld(t, dir, lockTestKey) {
		t.Fatal("worker exited but its session lock is still held")
	}
	if state, _ := readLaunchState(t, firstPath); state.Status != terminal.StatusExited {
		t.Fatalf("first worker final state = %+v", state)
	}
}

// TestStatesReportsUnknownWithoutAWorker pins the unknown-state rule: a
// recorded opening/running status with a free per-session lock is unknown, and
// unknown is never auto-restarted by opening the session again.
func TestStatesReportsUnknownWithoutAWorker(t *testing.T) {
	dir := t.TempDir()
	manager := mustNewManager(t, dir)
	manager.Executables["codex"] = selfExecutable(t)
	manager.Open = func(string, string) error { return nil }
	cwd := t.TempDir()
	home := t.TempDir()
	created := time.Now().UTC()

	// running state but no worker holds the lock => unknown.
	runningID := strings.Repeat("c1", 16)
	runningPath := writeLaunchSpec(t, dir, terminal.Spec{
		ID: runningID, Key: lockTestKey, Agent: "codex", SessionID: testSessionID,
		CWD: cwd, Home: home, Executable: selfExecutable(t), Created: created,
	})
	writeLaunchState(t, runningPath, terminal.State{
		ID: runningID, Key: lockTestKey, Agent: "codex", CWD: cwd,
		Status: terminal.StatusRunning, Created: created,
	})
	launch := findLaunch(t, manager.States(), runningID)
	if launch.Status != terminal.StatusUnknown {
		t.Fatalf("running state without worker = %q, want unknown", launch.Status)
	}

	// Unknown must block a reopen with the same launch ID and must not start a
	// second worker.
	_, err := manager.Launch(lockTestKey, "codex", testSessionID, cwd, home)
	if id, status, ok := terminal.ConflictDetails(err); !ok || id != runningID || status != terminal.StatusUnknown {
		t.Fatalf("open over unknown = %v (id=%q status=%q)", err, id, status)
	}
	specs, _ := filepath.Glob(filepath.Join(dir, "launches", "*.json"))
	if len(specs) != 1 {
		t.Fatalf("unknown launch was auto-restarted: %v", specs)
	}

	// A recorded opening status without a worker is unknown too, immediately.
	openingID := strings.Repeat("c2", 16)
	openingPath := writeLaunchSpec(t, dir, terminal.Spec{
		ID: openingID, Key: "1234" + lockTestKey[4:], Agent: "codex", SessionID: testSessionID,
		CWD: cwd, Home: home, Executable: selfExecutable(t), Created: created,
	})
	writeLaunchState(t, openingPath, terminal.State{
		ID: openingID, Key: "1234" + lockTestKey[4:], Agent: "codex", CWD: cwd,
		Status: terminal.StatusOpening, Created: created,
	})
	if got := findLaunch(t, manager.States(), openingID).Status; got != terminal.StatusUnknown {
		t.Fatalf("opening state without worker = %q, want unknown", got)
	}

	// A recorded opening status with a live lock stays opening.
	liveKey := strings.Repeat("d1", 16)
	liveID := strings.Repeat("d2", 16)
	livePath := writeLaunchSpec(t, dir, terminal.Spec{
		ID: liveID, Key: liveKey, Agent: "codex", SessionID: testSessionID,
		CWD: cwd, Home: home, Executable: selfExecutable(t), Created: created,
	})
	writeLaunchState(t, livePath, terminal.State{
		ID: liveID, Key: liveKey, Agent: "codex", CWD: cwd,
		Status: terminal.StatusOpening, Created: created,
	})
	release := holdKeyLock(t, dir, liveKey)
	if got := findLaunch(t, manager.States(), liveID).Status; got != terminal.StatusOpening {
		t.Fatalf("opening state with live worker = %q", got)
	}
	release()
	if got := findLaunch(t, manager.States(), liveID).Status; got != terminal.StatusUnknown {
		t.Fatalf("opening state after worker died = %q, want unknown", got)
	}

	// No state file yet: a recent launch is still opening, an old one is unknown.
	freshID := strings.Repeat("e1", 16)
	writeLaunchSpec(t, dir, terminal.Spec{
		ID: freshID, Key: strings.Repeat("e2", 16), Agent: "codex", SessionID: testSessionID,
		CWD: cwd, Home: home, Executable: selfExecutable(t), Created: time.Now().UTC(),
	})
	if got := findLaunch(t, manager.States(), freshID).Status; got != terminal.StatusOpening {
		t.Fatalf("fresh launch without state = %q, want opening", got)
	}
	oldID := strings.Repeat("e3", 16)
	writeLaunchSpec(t, dir, terminal.Spec{
		ID: oldID, Key: strings.Repeat("e4", 16), Agent: "codex", SessionID: testSessionID,
		CWD: cwd, Home: home, Executable: selfExecutable(t), Created: time.Now().Add(-time.Hour).UTC(),
	})
	if got := findLaunch(t, manager.States(), oldID).Status; got != terminal.StatusUnknown {
		t.Fatalf("old launch without state = %q, want unknown", got)
	}

	// A terminal state is reported as recorded, never turned into unknown.
	exitedID := strings.Repeat("f1", 16)
	exitedPath := writeLaunchSpec(t, dir, terminal.Spec{
		ID: exitedID, Key: strings.Repeat("f2", 16), Agent: "codex", SessionID: testSessionID,
		CWD: cwd, Home: home, Executable: selfExecutable(t), Created: created,
	})
	writeLaunchState(t, exitedPath, terminal.State{
		ID: exitedID, Key: strings.Repeat("f2", 16), Agent: "codex", CWD: cwd,
		Status: terminal.StatusExited, Created: created,
	})
	if got := findLaunch(t, manager.States(), exitedID).Status; got != terminal.StatusExited {
		t.Fatalf("exited state = %q", got)
	}
}

// TestAcknowledgeClearsUnknownWithoutKillingAWorker pins the acknowledgement
// contract: only the named unknown launch is cleared, a live worker for another
// session keeps running, and a live launch itself cannot be cleared.
func TestAcknowledgeClearsUnknownWithoutKillingAWorker(t *testing.T) {
	dir := t.TempDir()
	manager := mustNewManager(t, dir)
	manager.Executables["codex"] = selfExecutable(t)
	manager.Open = func(string, string) error { return nil }
	cwd := t.TempDir()
	home := t.TempDir()
	created := time.Now().UTC()

	// A stale unknown launch for one session.
	staleKey := strings.Repeat("11", 16)
	staleID := strings.Repeat("12", 16)
	stalePath := writeLaunchSpec(t, dir, terminal.Spec{
		ID: staleID, Key: staleKey, Agent: "codex", SessionID: testSessionID,
		CWD: cwd, Home: home, Executable: selfExecutable(t), Created: created,
	})
	writeLaunchState(t, stalePath, terminal.State{
		ID: staleID, Key: staleKey, Agent: "codex", CWD: cwd,
		Status: terminal.StatusRunning, Created: created,
	})

	// A different, still-running worker holding its own session lock.
	liveKey := strings.Repeat("21", 16)
	liveID := strings.Repeat("22", 16)
	livePath := writeLaunchSpec(t, dir, terminal.Spec{
		ID: liveID, Key: liveKey, Agent: "codex", SessionID: testSessionID,
		CWD: cwd, Home: home, Executable: selfExecutable(t), Created: created,
	})
	writeLaunchState(t, livePath, terminal.State{
		ID: liveID, Key: liveKey, Agent: "codex", CWD: cwd,
		Status: terminal.StatusRunning, Created: created,
	})
	release := holdKeyLock(t, dir, liveKey)
	defer release()

	if got := findLaunch(t, manager.States(), staleID).Status; got != terminal.StatusUnknown {
		t.Fatalf("stale launch = %q, want unknown", got)
	}
	if err := manager.Acknowledge(staleID); err != nil {
		t.Fatalf("acknowledge stale launch: %v", err)
	}
	if got := findLaunch(t, manager.States(), staleID).Status; got != terminal.StatusExited {
		t.Fatalf("acknowledged launch = %q, want exited", got)
	}
	// The unrelated live worker survives: its lock is still held and its state
	// is untouched.
	if !keyLockHeld(t, dir, liveKey) {
		t.Fatal("acknowledging a stale launch released another session's lock")
	}
	if state, _ := readLaunchState(t, livePath); state.Status != terminal.StatusRunning {
		t.Fatalf("acknowledge changed a live launch state: %+v", state)
	}
	if got := findLaunch(t, manager.States(), liveID).Status; got != terminal.StatusRunning {
		t.Fatalf("live launch = %q, want running", got)
	}

	// The live launch itself cannot be cleared while its worker is alive.
	if err := manager.Acknowledge(liveID); err == nil {
		t.Fatal("acknowledged a launch whose worker still holds the lock")
	} else if !strings.Contains(err.Error(), "仍在运行") {
		t.Fatalf("live acknowledge error = %v", err)
	}
	if state, _ := readLaunchState(t, livePath); state.Status != terminal.StatusRunning {
		t.Fatalf("refused acknowledge changed the live state: %+v", state)
	}

	// Once the worker is gone the same launch can be acknowledged.
	release()
	if err := manager.Acknowledge(liveID); err != nil {
		t.Fatalf("acknowledge after worker exit: %v", err)
	}
	if got := findLaunch(t, manager.States(), liveID).Status; got != terminal.StatusExited {
		t.Fatalf("acknowledged live launch = %q, want exited", got)
	}

	// Acknowledging the stale launch makes its session openable again.
	launch, err := manager.Launch(staleKey, "codex", testSessionID, cwd, home)
	if err != nil {
		t.Fatalf("open after acknowledge: %v", err)
	}
	if launch.ID == staleID {
		t.Fatal("open after acknowledge reused the acknowledged launch ID")
	}

	// Unknown and malformed IDs are rejected, never silently accepted.
	if err := manager.Acknowledge("no-such-launch"); err == nil {
		t.Fatal("acknowledged an unknown launch ID")
	}
	if err := manager.Acknowledge("../escape"); err == nil {
		t.Fatal("accepted a path-like launch ID")
	}
}

// TestDataDirLockAllowsOnlyOneService pins the data-directory lock: a second
// service for the same directory is refused with a readable message, and a
// fresh Manager after shutdown still sees the persisted launch registry.
func TestDataDirLockAllowsOnlyOneService(t *testing.T) {
	dir := t.TempDir()
	cwd := t.TempDir()
	home := t.TempDir()

	lease, err := datalock.Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	first, err := newManagerForTest(dir)
	if err != nil {
		t.Fatal(err)
	}
	first.Executables["codex"] = selfExecutable(t)
	first.Open = func(string, string) error { return nil }
	launch, err := first.Launch(lockTestKey, "codex", testSessionID, cwd, home)
	if err != nil {
		t.Fatal(err)
	}
	writeLaunchState(t, launchSpecPath(dir, launch.ID), terminal.State{
		ID: launch.ID, Key: lockTestKey, Agent: "codex", CWD: cwd,
		Status: terminal.StatusExited, Created: launch.Created,
	})

	second, err := datalock.Acquire(dir)
	if err == nil {
		_ = second.Close()
		t.Fatal("a second Manager acquired the same data directory")
	}
	for _, want := range []string{"数据目录", "另一个 AgentRepo"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("data-dir lock error %q lacks %q", err, want)
		}
	}

	if err := lease.Unlock(); err != nil {
		t.Fatal(err)
	}
	restarted, err := newManagerForTest(dir)
	if err != nil {
		t.Fatalf("restart after close: %v", err)
	}
	states := restarted.States()
	if len(states) != 1 || states[0].ID != launch.ID || states[0].Status != terminal.StatusExited {
		t.Fatalf("restart lost the launch registry: %+v", states)
	}
}

// TestStatesCapsAndOrdersLaunchHistory keeps /api/status bounded: the newest
// maxListedLaunches terminal records, oldest first, so the UI's "last match is
// newest" rule keeps working. Live records are covered separately.
func TestStatesCapsAndOrdersLaunchHistory(t *testing.T) {
	dir := t.TempDir()
	manager := mustNewManager(t, dir)
	cwd := t.TempDir()
	home := t.TempDir()
	base := time.Now().Add(-time.Hour).UTC()
	for i := 0; i < terminal.MaxListedLaunches+5; i++ {
		id := fmt.Sprintf("%032x", i+1)
		key := fmt.Sprintf("%032x", 1000+i)
		writeLaunchSpec(t, dir, terminal.Spec{
			ID: id, Key: key,
			Agent: "codex", SessionID: testSessionID, CWD: cwd,
			Home: home, Executable: selfExecutable(t),
			Created: base.Add(time.Duration(i) * time.Second),
		})
		writeLaunchState(t, launchSpecPath(dir, id), terminal.State{
			ID: id, Key: key, Agent: "codex", CWD: cwd,
			Status: terminal.StatusExited, Created: base.Add(time.Duration(i) * time.Second),
		})
	}
	states := manager.States()
	if len(states) != terminal.MaxListedLaunches {
		t.Fatalf("states = %d, want capped %d", len(states), terminal.MaxListedLaunches)
	}
	for i := 1; i < len(states); i++ {
		if states[i].Created.Before(states[i-1].Created) {
			t.Fatalf("states are not oldest-first at %d", i)
		}
	}
	last := fmt.Sprintf("%032x", terminal.MaxListedLaunches+5)
	if states[len(states)-1].ID != last {
		t.Fatalf("newest launch = %q, want %q", states[len(states)-1].ID, last)
	}
}

// TestStatesNeverDropsALiveLaunchBeyondTheHistoryCap is the /api/status
// regression for a long-lived terminal: more than maxListedLaunches exited
// records must not push its launch out of the list, otherwise the UI loses the
// terminal entry and a 409 launchId cannot be resolved.
func TestStatesNeverDropsALiveLaunchBeyondTheHistoryCap(t *testing.T) {
	dir := t.TempDir()
	manager := mustNewManager(t, dir)
	cwd := t.TempDir()
	home := t.TempDir()
	base := time.Now().Add(-24 * time.Hour).UTC()
	for i := 0; i < terminal.MaxListedLaunches+20; i++ {
		id := fmt.Sprintf("%032x", i+1)
		key := fmt.Sprintf("%032x", 10000+i)
		writeLaunchSpec(t, dir, terminal.Spec{
			ID: id, Key: key,
			Agent: "codex", SessionID: testSessionID, CWD: cwd,
			Home: home, Executable: selfExecutable(t),
			Created: base.Add(time.Duration(i) * time.Second),
		})
		writeLaunchState(t, launchSpecPath(dir, id), terminal.State{
			ID: id, Key: key, Agent: "codex", CWD: cwd,
			Status: terminal.StatusExited, Created: base.Add(time.Duration(i) * time.Second),
		})
	}

	liveKey := strings.Repeat("ab", 16)
	liveID := strings.Repeat("cd", 16)
	// The live launch started before every terminal record: a long-lived
	// terminal is exactly the case an age-based cap would silently drop.
	liveCreated := base.Add(-time.Hour)
	writeLaunchSpec(t, dir, terminal.Spec{
		ID: liveID, Key: liveKey, Agent: "codex", SessionID: testSessionID,
		CWD: cwd, Home: home, Executable: selfExecutable(t),
		Created: liveCreated,
	})
	writeLaunchState(t, launchSpecPath(dir, liveID), terminal.State{
		ID: liveID, Key: liveKey, Agent: "codex", CWD: cwd,
		Status: terminal.StatusRunning, Created: liveCreated,
	})
	release := holdKeyLock(t, dir, liveKey)
	defer release()

	states := manager.States()
	var found terminal.Launch
	for _, state := range states {
		if state.ID == liveID {
			found = state
			break
		}
	}
	if found.ID == "" {
		t.Fatalf("live launch %s was dropped from %d states", liveID, len(states))
	}
	if found.Status != terminal.StatusRunning {
		t.Fatalf("live launch status = %q", found.Status)
	}
	terminals := 0
	for _, state := range states {
		if state.Status == terminal.StatusExited || state.Status == terminal.StatusFailed {
			terminals++
		}
	}
	if terminals > terminal.MaxListedLaunches {
		t.Fatalf("terminal history = %d, want capped at %d", terminals, terminal.MaxListedLaunches)
	}
}

// TestLaunchRefusesSecondExecutorAcrossDifferentKeys is the A1 regression:
// a live new-session launch is keyed on (agent, cwd), a resumed session on
// (agent, native ID). Before this check, "继续会话" started a second Agent on
// the same native session as soon as the new session's transcript landed.
func TestLaunchRefusesSecondExecutorAcrossDifferentKeys(t *testing.T) {
	dir := t.TempDir()
	manager := mustNewManager(t, dir)
	cwd := t.TempDir()
	home := t.TempDir()
	manager.Executables["codex"] = selfExecutable(t)
	manager.Executables["claude"] = selfExecutable(t)
	manager.Open = func(string, string) error { return nil }

	created, err := manager.Launch("", "codex", "", cwd, home)
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	if created.Status != terminal.StatusOpening {
		t.Fatalf("new launch = %+v", created)
	}

	_, err = manager.Launch(lockTestKey, "codex", testSessionID, cwd, home)
	id, status, ok := terminal.ConflictDetails(err)
	if !ok || id != created.ID || status != terminal.StatusOpening {
		t.Fatalf("continue during new launch = %v (id=%q status=%q ok=%v)", err, id, status, ok)
	}
	if message, _ := terminal.UserMessage(err); !strings.Contains(message, "该目录") {
		t.Fatalf("conflict message does not explain the directory: %q", message)
	}

	// A pending new-session launch also blocks a second new session in the same
	// directory, while a different directory and a different Agent are free.
	if _, err := manager.Launch("", "codex", "", cwd, home); err == nil {
		t.Fatal("a second new session in the same directory was accepted")
	}
	otherCWD := t.TempDir()
	if _, err := manager.Launch("", "codex", "", otherCWD, home); err != nil {
		t.Fatalf("different directory was blocked: %v", err)
	}
	if _, err := manager.Launch(strings.Repeat("ab", 16), "claude", testSessionID, otherCWD, home); err != nil {
		t.Fatalf("different agent was blocked: %v", err)
	}

	// Two resumed sessions may share a working directory: only an unbound
	// new-session launch conflicts with a resumed one.
	sharedCWD := t.TempDir()
	if _, err := manager.Launch(strings.Repeat("ad", 16), "codex", "33333333-3333-4333-8333-333333333333", sharedCWD, home); err != nil {
		t.Fatalf("first resumed session: %v", err)
	}
	if _, err := manager.Launch(strings.Repeat("ac", 16), "codex", "22222222-2222-4222-8222-222222222222", sharedCWD, home); err != nil {
		t.Fatalf("a second resumed session was blocked: %v", err)
	}

	// Once the new-session terminal exits, continuing the native session works.
	writeLaunchState(t, launchSpecPath(dir, created.ID), terminal.State{
		ID: created.ID, Key: created.Key, Agent: "codex", CWD: cwd,
		Status: terminal.StatusExited, Created: created.Created,
	})
	resumed, err := manager.Launch(lockTestKey, "codex", testSessionID, cwd, home)
	if err != nil {
		t.Fatalf("continue after the new-session terminal exited: %v", err)
	}
	if resumed.ID == created.ID {
		t.Fatal("resumed launch reused the new-session launch ID")
	}

	// And the reverse direction: a live resumed launch blocks a new session in
	// the same directory.
	if _, err := manager.Launch("", "codex", "", cwd, home); err == nil {
		t.Fatal("new session was accepted while a resumed terminal is live")
	}
}

// TestStatesTreatsUnrecognizedStatusAsUnknown is the A3 regression: an empty or
// unknown worker-written status used to become a permanent "opening" record
// that could never be acknowledged or reopened.
func TestStatesTreatsUnrecognizedStatusAsUnknown(t *testing.T) {
	dir := t.TempDir()
	manager := mustNewManager(t, dir)
	cwd := t.TempDir()
	home := t.TempDir()
	created := time.Now().Add(-time.Hour).UTC()
	for i, status := range []string{"", "weird"} {
		key := fmt.Sprintf("%032x", 700+i)
		id := fmt.Sprintf("%032x", 800+i)
		writeLaunchSpec(t, dir, terminal.Spec{
			ID: id, Key: key, Agent: "codex", SessionID: testSessionID,
			CWD: cwd, Home: home, Executable: selfExecutable(t), Created: created,
		})
		writeLaunchState(t, launchSpecPath(dir, id), terminal.State{
			ID: id, Key: key, Agent: "codex", CWD: cwd,
			Status: status, Created: created,
		})
		launch := findLaunch(t, manager.States(), id)
		if launch.Status != terminal.StatusUnknown {
			t.Fatalf("status %q reported as %q, want unknown", status, launch.Status)
		}
		if err := manager.Acknowledge(id); err != nil {
			t.Fatalf("acknowledge status %q: %v", status, err)
		}
		if got := findLaunch(t, manager.States(), id).Status; got != terminal.StatusExited {
			t.Fatalf("acknowledged status %q = %q, want exited", status, got)
		}
	}
}

// TestAcknowledgeRefusesRecordedExitWhileWorkerHoldsLock is the other A3
// regression: the state file said exited, but the worker still owned the session
// lock. Checking only the derived status released a live reservation.
func TestAcknowledgeRefusesRecordedExitWhileWorkerHoldsLock(t *testing.T) {
	dir := t.TempDir()
	manager := mustNewManager(t, dir)
	cwd := t.TempDir()
	home := t.TempDir()
	key := strings.Repeat("31", 16)
	id := strings.Repeat("32", 16)
	writeLaunchSpec(t, dir, terminal.Spec{
		ID: id, Key: key, Agent: "codex", SessionID: testSessionID,
		CWD: cwd, Home: home, Executable: selfExecutable(t), Created: time.Now().UTC(),
	})
	writeLaunchState(t, launchSpecPath(dir, id), terminal.State{
		ID: id, Key: key, Agent: "codex", CWD: cwd,
		Status: terminal.StatusExited, Created: time.Now().UTC(),
	})
	release := holdKeyLock(t, dir, key)
	defer release()

	err := manager.Acknowledge(id)
	if err == nil {
		t.Fatal("acknowledged a launch whose worker still holds the session lock")
	}
	if message, ok := terminal.UserMessage(err); !ok || !strings.Contains(message, "仍在运行") {
		t.Fatalf("acknowledge error = %v", err)
	}
	if launchID, _, ok := terminal.ConflictDetails(err); !ok || launchID != id {
		t.Fatalf("acknowledge error lacks launch details: id=%q ok=%v", launchID, ok)
	}
	if !keyLockHeld(t, dir, key) {
		t.Fatal("refused acknowledge released the worker's session lock")
	}
	if state, _ := readLaunchState(t, launchSpecPath(dir, id)); state.Status != terminal.StatusExited {
		t.Fatalf("refused acknowledge changed the state: %+v", state)
	}

	// Once the worker is gone the same record can be acknowledged.
	release()
	if err := manager.Acknowledge(id); err != nil {
		t.Fatalf("acknowledge after the worker exited: %v", err)
	}
}
