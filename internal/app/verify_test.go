package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	content "agentrepo/internal/content"
	"agentrepo/internal/storage/contentfs"
	"agentrepo/internal/testsupport"
)

func seedHubBlob(t *testing.T, dir string, data []byte) string {
	t.Helper()
	ctx := context.Background()
	svc, err := testsupport.OpenHub(dir)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	caller := content.BlobCaller{Repos: []string{"*"}, Local: true}
	state, err := svc.Blobs().Init(ctx, content.BlobSpec{
		SHA256: digest, Size: int64(len(data)), PartSize: 4, Project: "/work/a",
	}, caller)
	if err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= state.PartCount; n++ {
		start := int64(n-1) * state.PartSize
		end := min(start+state.PartSize, int64(len(data)))
		chunk := data[start:end]
		partSum := sha256.Sum256(chunk)
		if _, err := svc.Blobs().PutPart(ctx, state.UploadID, caller, n,
			hex.EncodeToString(partSum[:]), bytes.NewReader(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.Blobs().Complete(ctx, state.UploadID, caller); err != nil {
		t.Fatal(err)
	}
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	return digest
}

func TestVerifyCommandReportsContentDamage(t *testing.T) {
	dir := t.TempDir()
	digest := seedHubBlob(t, dir, []byte("verify-cli"))

	var out strings.Builder
	err := Run(context.Background(), Config{Kind: Verify, DataDir: dir, Output: &out})
	if err != nil {
		t.Fatalf("healthy verify: %v (%s)", err, out.String())
	}
	if !strings.Contains(out.String(), `"ok": true`) || !strings.Contains(out.String(), `"objects": 1`) {
		t.Fatalf("healthy report = %s", out.String())
	}

	objectPath := filepath.Join(contentfs.ObjectsDir(dir), digest[:2], digest)
	if err := os.Remove(objectPath); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	err = Run(context.Background(), Config{Kind: Verify, DataDir: dir, Output: &out})
	if err == nil || !strings.Contains(err.Error(), "内容校验未通过") {
		t.Fatalf("damaged verify error = %v", err)
	}
	if !strings.Contains(out.String(), `"ok": false`) || !strings.Contains(out.String(), `"missing": 1`) {
		t.Fatalf("damaged report = %s", out.String())
	}
}

func TestVerifyCommandNeedsDatabase(t *testing.T) {
	var out strings.Builder
	err := Run(context.Background(), Config{Kind: Verify, DataDir: t.TempDir(), Output: &out})
	if err == nil || !strings.Contains(err.Error(), "找不到 Hub 数据库") {
		t.Fatalf("verify without database error = %v", err)
	}
}
