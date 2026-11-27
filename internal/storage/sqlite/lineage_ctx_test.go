package sqlite

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"agentrepo/internal/sessions/lineage"
)

// TestProtocolTransactionCancelsWhileWaitingForWriter proves that cancellation
// is still active while BeginTx waits for the single writer connection. A
// request that times out in the queue must not acquire the lock later and then
// run with a detached context.
func TestProtocolTransactionCancelsWhileWaitingForWriter(t *testing.T) {
	s := openTestStore(t)

	// Hold the only writer connection with an admitted transaction. BeginTx for
	// the protocol transaction can then only wait.
	held, err := s.write.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	heldOpen := true
	defer func() {
		if heldOpen {
			_ = held.Rollback()
		}
	}()

	entered := make(chan struct{})
	var once sync.Once
	protocolTransactionTestHook = func(active bool) {
		if active {
			once.Do(func() { close(entered) })
		}
	}
	t.Cleanup(func() { protocolTransactionTestHook = nil })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- s.ProtocolTransaction(ctx, func(lineage.Transaction) error {
			t.Error("callback ran even though the lock wait was cancelled")
			return nil
		})
	}()

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("protocol transaction never reached the writer queue")
	}
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("waiting writer returned %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled writer wait did not return")
	}

	if err := held.Rollback(); err != nil {
		t.Fatal(err)
	}
	heldOpen = false

	var lineages int
	if err := s.read.QueryRow(`SELECT COUNT(*) FROM protocol_lineages`).Scan(&lineages); err != nil {
		t.Fatal(err)
	}
	if lineages != 0 {
		t.Fatalf("cancelled transaction wrote %d lineage rows", lineages)
	}
}

// TestProtocolTransactionFinishesAdmittedChangeAfterCancellation covers the
// other half of the rule: once BeginTx has admitted the transaction, a caller
// cancellation must not interrupt the statements or the commit.
func TestProtocolTransactionFinishesAdmittedChangeAfterCancellation(t *testing.T) {
	s := openTestStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	want := lineage.Runtime{DeviceID: "ctx-device", ID: "ctx-runtime", MachineID: "ctx-machine"}
	err := s.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		cancel()
		<-ctx.Done()
		// The transaction context is detached, so these writes still land.
		if err := tx.PutRuntime(want); err != nil {
			return err
		}
		return tx.PutRuntime(lineage.Runtime{DeviceID: "ctx-device-2", ID: "ctx-runtime-2", MachineID: "ctx-machine-2"})
	})
	if err != nil {
		t.Fatalf("admitted transaction failed after cancellation: %v", err)
	}

	var got lineage.Runtime
	err = s.ProtocolReadTransaction(context.Background(), func(tx lineage.ReadTransaction) error {
		var readErr error
		got, readErr = tx.Runtime(want.DeviceID)
		return readErr
	})
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("runtime = %+v, want %+v", got, want)
	}
}

// TestProtocolTransactionRejectsAlreadyCancelledContext keeps the cheap
// pre-check: a cancelled request must never open a transaction at all.
func TestProtocolTransactionRejectsAlreadyCancelledContext(t *testing.T) {
	s := openTestStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := s.ProtocolTransaction(ctx, func(lineage.Transaction) error {
		t.Error("callback ran for an already cancelled context")
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}

// TestProtocolReadTransactionRejectsAlreadyCancelledContext applies the same
// admission rule to the pure-read transaction path.
func TestProtocolReadTransactionRejectsAlreadyCancelledContext(t *testing.T) {
	s := openTestStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := s.ProtocolReadTransaction(ctx, func(lineage.ReadTransaction) error {
		t.Error("read callback ran for an already cancelled context")
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}
