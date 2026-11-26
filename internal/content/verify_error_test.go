package content_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	. "agentrepo/internal/content"
	testsupport "agentrepo/internal/testsupport"
)

// reverifyErrorStore delegates every store operation except the verification
// audit write, which fails on demand.
type reverifyErrorStore struct {
	Store
	err error
}

func (s reverifyErrorStore) ReverifyBlobObject(context.Context, string, time.Time) error {
	return s.err
}

// TestVerifyObjectSurfacesAuditWriteFailure proves the re-hash result and the
// durable verification timestamp cannot drift apart silently: the caller sees a
// successful hash report plus the storage error.
func TestVerifyObjectSurfacesAuditWriteFailure(t *testing.T) {
	svc := testsupport.OpenService(t)
	ctx := context.Background()
	b := svc.Blobs()
	data := []byte("content-audit")
	sha := testsupport.BlobSHA(data)
	caller := deviceCaller("dev-a", "/work/a")
	spec := BlobSpec{SHA256: sha, Size: int64(len(data)), PartSize: 4, Project: "/work/a", SessionKey: "key-a", Kind: "native-session"}

	state, err := b.Init(ctx, spec, caller)
	if err != nil {
		t.Fatal(err)
	}
	testsupport.PutAllParts(t, b, state, caller, data)
	if _, err := b.Complete(ctx, state.UploadID, caller); err != nil {
		t.Fatal(err)
	}

	wrapped := NewBlobs(reverifyErrorStore{Store: svc.DB, err: errors.New("database is closed")}, svc.DataDir)
	report, err := wrapped.VerifyObject(ctx, sha)
	if err == nil {
		t.Fatal("verification audit write failure was swallowed")
	}
	if !report.OK {
		t.Fatalf("hash check result must stay OK, got %+v", report)
	}
	if !strings.Contains(err.Error(), "无法记录校验结果") {
		t.Fatalf("error = %v", err)
	}

	// The healthy service still records the successful check for retention.
	report, err = b.VerifyObject(ctx, sha)
	if err != nil || !report.OK {
		t.Fatalf("healthy verify = %+v %v", report, err)
	}
	object, ok, err := svc.DB.GetBlobObject(ctx, sha)
	if err != nil || !ok || object.VerifiedAt == nil {
		t.Fatalf("verified_at was not recorded: %+v %v %v", object, ok, err)
	}
}
