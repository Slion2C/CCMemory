package livesync

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/sessions"
)

// An oversized record must not block the cursor. It is consumed as an omitted
// record, and the records behind it are projected afterwards.
func TestOversizedRecordIsConsumedNotBlocking(t *testing.T) {
	big := `{"tool":"` + strings.Repeat("x", MaxProjectionBytes+4096) + `"}` + "\n"
	user := `{"type":"user","message":"after the big one"}` + "\n"
	path := filepath.Join(t.TempDir(), "r.jsonl")
	if err := os.WriteFile(path, []byte(big+user), 0o600); err != nil {
		t.Fatal(err)
	}
	decode := func(head []byte) []sessions.Message {
		return []sessions.Message{{Role: "user", Text: string(head)}}
	}
	state := ProjectionState{SourceKey: "s"}
	sawUser := false
	for round := 0; round < 4 && !sawUser; round++ {
		recs, err := ReadRawRecords(context.Background(), path, state.Offset, ReadLimits{MaxRecords: 100, MaxBytes: 1 << 20, HeadBytes: 4096}, decode)
		if err != nil {
			t.Fatal(err)
		}
		batch, err := PlanProjection(state, "h", int64(len(big)+len(user)), recs, nil)
		if err != nil {
			t.Fatal(err)
		}
		if batch.Empty() {
			t.Fatalf("round %d: empty batch while %d bytes remain (stuck cursor)", round, int64(len(big)+len(user))-state.Offset)
		}
		for _, r := range batch.Records {
			if r.Omitted && len(r.Messages) != 0 {
				t.Fatal("an omitted record must carry no text")
			}
			for _, m := range r.Messages {
				if strings.Contains(m.Text, "after the big one") {
					sawUser = true
				}
			}
		}
		state, err = ApplyAck(state, batch)
		if err != nil {
			t.Fatal(err)
		}
	}
	if !sawUser {
		t.Fatal("the record after the oversized line was never projected")
	}
}

// A changed identity or a rewritten acknowledged prefix forces a new generation.
func TestCheckedPlanRebasesWhenIdentityChanges(t *testing.T) {
	recs := makeRecords(0, `{"a":1}`)
	state := ProjectionState{SourceKey: srcKey, Generation: 1, FileHeadHash: "h", ProjectionHead: ProjectionHead{Offset: 8, Records: 1, Head: "x"}}
	batch, err := PlanProjectionChecked(state, "h", false, 8, recs, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !batch.Rebase || batch.Generation != 2 {
		t.Fatalf("identity change must rebase to generation 2: %+v", batch)
	}
}

// The ACK stores the identity and prefix that the envelope was stamped with.
func TestAckStoresIdentityAndPrefix(t *testing.T) {
	recs := makeRecords(0, `{"a":1}`)
	batch, _ := PlanProjection(ProjectionState{SourceKey: srcKey}, "h", sizeOf(recs), recs, nil)
	batch.Identity, batch.PrefixSHA256 = "file-1", "sum-1"
	next, err := ApplyAck(ProjectionState{SourceKey: srcKey}, batch)
	if err != nil {
		t.Fatal(err)
	}
	if next.Identity != "file-1" || next.PrefixSHA256 != "sum-1" {
		t.Fatalf("ACK dropped identity/prefix: %+v", next)
	}
}
