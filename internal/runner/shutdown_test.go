package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"agentrepo/internal/devices"
	"agentrepo/internal/sessions/lineage"
)

type shutdownTransport struct{}

func (shutdownTransport) Pair(context.Context, devices.PairInput) (string, error) {
	return "fixture-token", nil
}
func (shutdownTransport) Connect(context.Context, string) (Control, error) {
	return nil, ErrUnauthorized
}
func (shutdownTransport) ProtocolSnapshot(context.Context, string) (lineage.Snapshot, error) {
	return lineage.Snapshot{}, nil
}
func (shutdownTransport) ProtocolAction(context.Context, string, lineage.Request) (lineage.Result, error) {
	return lineage.Result{}, nil
}
func (shutdownTransport) ProtocolHistory(context.Context, string, string, int64) (lineage.HistoryPage, error) {
	return lineage.HistoryPage{}, nil
}

type shutdownProcess struct {
	events  *[]string
	name    string
	stopErr error
}

func (p *shutdownProcess) Pause(context.Context) error {
	*p.events = append(*p.events, p.name+".pause")
	return nil
}
func (p *shutdownProcess) Stop(context.Context) error {
	*p.events = append(*p.events, p.name+".stop")
	return p.stopErr
}
func (p *shutdownProcess) Close() error { *p.events = append(*p.events, p.name+".close"); return nil }

func TestClientShutdownJoinsBeforeProofAndClosesSupervisorLast(t *testing.T) {
	var events []string
	dir := t.TempDir()
	protocol := &ProtocolRunner{Dir: dir, Transport: shutdownTransport{}}
	executor := &Executor{Dir: dir}
	c := &Client{DataDir: dir, PairToken: "fixture-pair", Transport: shutdownTransport{}, Protocol: protocol, Executor: executor}
	c.BeforeClose = func() error {
		events = append(events, "live.join")
		protocol.processes["run"] = &shutdownProcess{events: &events, name: "protocol"}
		protocol.receipts["run"] = ProtocolReceipt{Run: lineage.Run{ID: "run"}}
		executor.processes["legacy"] = &shutdownProcess{events: &events, name: "executor"}
		return nil
	}
	if err := c.Run(context.Background(), nil); !errors.Is(err, ErrUnauthorized) {
		t.Fatal(err)
	}
	want := []string{"live.join", "protocol.pause", "protocol.stop", "protocol.close", "executor.close"}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("shutdown sequence: %v", events)
	}
	if !protocol.LocalStopped {
		t.Fatal("verified stop missing")
	}
}

func TestProtocolShutdownFailedStopDoesNotWriteRuntimeProof(t *testing.T) {
	var events []string
	p := &ProtocolRunner{Dir: t.TempDir(), Transport: shutdownTransport{}}
	if err := p.Bind("fixture", "runtime"); err != nil {
		t.Fatal(err)
	}
	p.runtime = lineage.Runtime{DeviceID: "fixture", ID: "runtime", Generation: 1}
	p.processes["run"] = &shutdownProcess{events: &events, name: "process", stopErr: errors.New("unverified tree")}
	p.receipts["run"] = ProtocolReceipt{Run: lineage.Run{ID: "run", Runtime: p.runtime}}
	if err := p.Close(); err == nil {
		t.Fatal("failed stop accepted")
	}
	if p.LocalStopped {
		t.Fatal("failed stop marked clean")
	}
	if _, err := os.Stat(filepath.Join(p.Dir, "runner", "stopped-runtime.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("false runtime proof")
	}
}

func TestProtocolShutdownBlockedWorkerDoesNotReleaseRuntime(t *testing.T) {
	p := &ProtocolRunner{Dir: t.TempDir(), Transport: shutdownTransport{}}
	if err := p.Bind("fixture", "runtime"); err != nil {
		t.Fatal(err)
	}
	// Bind refuses a runner whose shutdown is already unconfirmed, so the flag is set
	// after Bind, as client.Run does when its worker fails.
	p.ShutdownBlocked = true
	p.runtime = lineage.Runtime{DeviceID: "fixture", ID: "runtime", Generation: 1}
	_ = p.Close()
	if p.LocalStopped {
		t.Fatal("unjoined worker marked clean")
	}
	if _, err := os.Stat(filepath.Join(p.Dir, "runner", "stopped-runtime.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("false runtime proof")
	}
}
