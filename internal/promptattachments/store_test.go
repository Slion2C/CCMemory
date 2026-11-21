package promptattachments

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func pngBytes(tag string) []byte {
	return append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, []byte(tag)...)
}

func TestPutOpenAndSessionScope(t *testing.T) {
	dir := t.TempDir()
	store := New(dir)
	data := pngBytes("one")
	attachment, err := store.Put(bytes.NewReader(data), 1024, "hub-one", "photo.png", "image/png")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if attachment.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("sha = %q", attachment.SHA256)
	}
	got, reader, err := store.Open("hub-one", attachment.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	var read bytes.Buffer
	if _, err := read.ReadFrom(reader); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(read.Bytes(), data) || got.Name != "photo.png" {
		t.Fatalf("stored attachment mismatch: %+v", got)
	}
	if _, _, err := store.Open("other", attachment.SHA256); err == nil {
		t.Fatal("cross-session attachment access must fail")
	}
	// Objects are content-addressed and shared; metadata is isolated by session.
	if _, err := os.Stat(store.objectPath(attachment.SHA256)); err != nil {
		t.Fatalf("shared object is missing: %v", err)
	}
	if _, err := os.Stat(store.metaPath("hub-one", attachment.SHA256)); err != nil {
		t.Fatalf("session metadata is missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, attachment.SHA256)); !os.IsNotExist(err) {
		t.Fatalf("legacy flat layout must not be used: %v", err)
	}
}

func TestPutRejectsOversizeAndUnsafeName(t *testing.T) {
	store := New(t.TempDir())
	if _, err := store.Put(bytes.NewReader([]byte("12345")), 4, "hub", "a.png", "image/png"); err == nil {
		t.Fatal("oversize upload must fail")
	}
	for _, name := range []string{"", ".", "..", "../a.png", `a\b.png`, "a/b.png", " . "} {
		if _, err := store.Put(bytes.NewReader(pngBytes("x")), 1024, "hub", name, "image/png"); err == nil {
			t.Fatalf("unsafe name %q must fail", name)
		}
	}
}

// TestCleanNameRejectsUnsafeAndNeverUnderflows covers the P0-6 panic class:
// leading-dot names and absurdly long extensions used to produce
// "128 - len(ext) < 0", and byte truncation used to split UTF-8 runes.
func TestCleanNameRejectsUnsafeAndNeverUnderflows(t *testing.T) {
	for _, name := range []string{"", ".", "..", "../a.png", `a\b.png`, "a/b.png", "/tmp/a.png", " . "} {
		if got := CleanName(name); got != "" {
			t.Fatalf("CleanName(%q) = %q, want empty", name, got)
		}
	}
	cases := []string{
		"." + strings.Repeat("a", 200),
		strings.Repeat("a", 200),
		"a." + strings.Repeat("x", 200),
		strings.Repeat("中", 100),
		"图." + strings.Repeat("片", 100),
	}
	for _, name := range cases {
		got := CleanName(name)
		if got == "" {
			t.Fatalf("CleanName(%q) returned empty", name)
		}
		if len(got) > maxAttachmentNameBytes {
			t.Fatalf("CleanName(%q) is %d bytes, limit %d", name, len(got), maxAttachmentNameBytes)
		}
		if !utf8.ValidString(got) {
			t.Fatalf("CleanName(%q) split a UTF-8 rune: %q", name, got)
		}
		if strings.ContainsAny(got, `/\`) || got == "." || got == ".." {
			t.Fatalf("CleanName(%q) = %q is unsafe", name, got)
		}
	}
	// A normal name is preserved.
	if got := CleanName("photo.png"); got != "photo.png" {
		t.Fatalf("CleanName(photo.png) = %q", got)
	}
}

func TestPutIsolatesMetadataPerSessionForSameBlob(t *testing.T) {
	store := New(t.TempDir())
	data := pngBytes("shared")
	first, err := store.Put(bytes.NewReader(data), 1024, "hub-a", "a.png", "image/png")
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.Put(bytes.NewReader(data), 1024, "hub-b", "b.png", "image/png")
	if err != nil {
		t.Fatal(err)
	}
	if first.SHA256 != second.SHA256 {
		t.Fatal("identical bytes must share one object hash")
	}
	// The second upload must not overwrite the first session's ownership record.
	got, err := store.Meta("hub-a", first.SHA256)
	if err != nil || got.Name != "a.png" || got.SessionKey != "hub-a" {
		t.Fatalf("session-a metadata = %+v, err = %v", got, err)
	}
	got, err = store.Meta("hub-b", first.SHA256)
	if err != nil || got.Name != "b.png" || got.SessionKey != "hub-b" {
		t.Fatalf("session-b metadata = %+v, err = %v", got, err)
	}
	if store.metaPath("hub-a", first.SHA256) == store.metaPath("hub-b", first.SHA256) {
		t.Fatal("metadata paths must be isolated by session")
	}
}

func TestPutEnforcesSessionQuotaAndAllowsRetry(t *testing.T) {
	store := New(t.TempDir())
	first, err := store.Put(bytes.NewReader(pngBytes("0")), 1024, "hub-quota", "0.png", "image/png")
	if err != nil {
		t.Fatal(err)
	}
	for index := 1; index < MaxAttachmentsPerSession; index++ {
		data := pngBytes(fmt.Sprint(index))
		if _, err := store.Put(bytes.NewReader(data), 1024, "hub-quota", fmt.Sprintf("%d.png", index), "image/png"); err != nil {
			t.Fatalf("upload %d: %v", index, err)
		}
	}
	if _, err := store.Put(bytes.NewReader(pngBytes("over")), 1024, "hub-quota", "over.png", "image/png"); err == nil || !strings.Contains(err.Error(), "上限") {
		t.Fatalf("quota error = %v", err)
	}
	// Retrying an upload that already succeeded is idempotent, not a quota hit.
	got, err := store.Put(bytes.NewReader(pngBytes("0")), 1024, "hub-quota", "0.png", "image/png")
	if err != nil {
		t.Fatalf("idempotent retry rejected: %v", err)
	}
	if got.SHA256 != first.SHA256 {
		t.Fatalf("retry returned %+v", got)
	}
}

func TestCleanupExpiresByModTimeAndKeepsSharedObjects(t *testing.T) {
	store := New(t.TempDir())
	sharedData := pngBytes("shared-object")
	expiredData := pngBytes("expired-object")
	sharedA, err := store.Put(bytes.NewReader(sharedData), 1024, "hub-a", "a.png", "image/png")
	if err != nil {
		t.Fatal(err)
	}
	sharedB, err := store.Put(bytes.NewReader(sharedData), 1024, "hub-b", "b.png", "image/png")
	if err != nil {
		t.Fatal(err)
	}
	expired, err := store.Put(bytes.NewReader(expiredData), 1024, "hub-b", "c.png", "image/png")
	if err != nil {
		t.Fatal(err)
	}

	old := time.Now().Add(-2 * DefaultTTL)
	age := func(path string) {
		t.Helper()
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	age(store.metaPath("hub-a", sharedA.SHA256))
	age(store.metaPath("hub-b", expired.SHA256))
	age(store.objectPath(expired.SHA256))

	result, err := store.Cleanup(time.Now(), DefaultTTL)
	if err != nil {
		t.Fatal(err)
	}
	if result.Attachments != 2 || result.Objects != 1 {
		t.Fatalf("cleanup result = %+v, want 2 attachments and 1 object", result)
	}
	if _, err := store.Meta("hub-a", sharedA.SHA256); err == nil {
		t.Fatal("expired session-a metadata survived cleanup")
	}
	if _, err := store.Meta("hub-b", expired.SHA256); err == nil {
		t.Fatal("expired session-b metadata survived cleanup")
	}
	// The shared object survives because a live metadata record still owns it.
	if _, file, err := store.Open("hub-b", sharedB.SHA256); err != nil {
		t.Fatalf("shared object was collected while still referenced: %v", err)
	} else {
		_ = file.Close()
	}
	if _, err := os.Stat(store.objectPath(expired.SHA256)); !os.IsNotExist(err) {
		t.Fatalf("unreferenced object survived cleanup: %v", err)
	}

	// A second pass with a fresh clock removes nothing.
	result, err = store.Cleanup(time.Now(), DefaultTTL)
	if err != nil || result.Attachments != 0 || result.Objects != 0 {
		t.Fatalf("second cleanup = %+v, err = %v", result, err)
	}
}

func TestCleanupKeepsRecentOrphanObjectUntilTTL(t *testing.T) {
	store := New(t.TempDir())
	attachment, err := store.Put(bytes.NewReader(pngBytes("orphan")), 1024, "hub", "o.png", "image/png")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate the crash window between the object write and the metadata write.
	if err := os.Remove(store.metaPath("hub", attachment.SHA256)); err != nil {
		t.Fatal(err)
	}
	result, err := store.Cleanup(time.Now(), DefaultTTL)
	if err != nil || result.Objects != 0 {
		t.Fatalf("recent orphan cleanup = %+v, err = %v", result, err)
	}
	if _, err := os.Stat(store.objectPath(attachment.SHA256)); err != nil {
		t.Fatalf("recent orphan object removed before TTL: %v", err)
	}
	old := time.Now().Add(-2 * DefaultTTL)
	if err := os.Chtimes(store.objectPath(attachment.SHA256), old, old); err != nil {
		t.Fatal(err)
	}
	result, err = store.Cleanup(time.Now(), DefaultTTL)
	if err != nil || result.Objects != 1 {
		t.Fatalf("stale orphan cleanup = %+v, err = %v", result, err)
	}
}
