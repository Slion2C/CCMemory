package handoffadapter_test

import (
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffadapter"
)

func TestReceiptStoreKeepsOneReceiptAcrossAttempts(t *testing.T) {
	store := handoffadapter.ReceiptStore{DataDir: t.TempDir()}
	record := handoff.Record{ID: "ho-1", Attempt: 1, TargetLineageID: "lin-target", TargetCwd: "/work"}
	if err := store.Save(record, handoffadapter.CreatedSession{
		ThreadID: "thread-1", NativePath: "/home/codex/sessions/thread-1.jsonl",
		TurnStatus: "completed", FirstTurnCompleted: true, Recovered: true,
	}); err != nil {
		t.Fatal(err)
	}
	loaded, found, err := store.Load(record)
	if err != nil || !found {
		t.Fatalf("load: %v %v", found, err)
	}
	if loaded.ThreadID != "thread-1" || loaded.TargetLineageID != "lin-target" || loaded.CWD != "/work" {
		t.Fatalf("receipt = %+v", loaded)
	}

	retried := record
	retried.Attempt = 2
	if err := store.Save(retried, handoffadapter.CreatedSession{
		ThreadID: "thread-1", NativePath: "/home/codex/sessions/thread-1.jsonl",
	}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "ho-1-2.json" {
		t.Fatalf("receipts = %v", entries)
	}
	loaded, found, err = store.Load(retried)
	if err != nil || !found || loaded.Attempt != 2 {
		t.Fatalf("load retried: %+v %v %v", loaded, found, err)
	}
}

func TestReceiptStoreRejectsCorruptOrMismatchedReceipts(t *testing.T) {
	store := handoffadapter.ReceiptStore{DataDir: t.TempDir()}
	record := handoff.Record{ID: "ho-1", Attempt: 1}
	path := store.Path(record)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Load(record); err == nil {
		t.Fatal("corrupt receipt accepted")
	}
	if err := os.WriteFile(path, []byte(`{"handoffId":"other","threadId":"t"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Load(record); err == nil {
		t.Fatal("mismatched receipt accepted")
	}
}

func TestReceiptStoreClearIsIdempotent(t *testing.T) {
	store := handoffadapter.ReceiptStore{DataDir: t.TempDir()}
	record := handoff.Record{ID: "ho-1", Attempt: 1}
	store.Clear(record)
	if err := store.Save(record, handoffadapter.CreatedSession{ThreadID: "thread-1"}); err != nil {
		t.Fatal(err)
	}
	store.Clear(record)
	store.Clear(record)
	if _, found, err := store.Load(record); err != nil || found {
		t.Fatalf("receipt survived clear: %v %v", found, err)
	}
}
