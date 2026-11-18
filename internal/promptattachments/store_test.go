package promptattachments

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func TestPutOpenAndSessionScope(t *testing.T) {
	dir := t.TempDir()
	store := New(dir)
	data := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 1, 2, 3}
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
	if _, err := os.Stat(filepath.Join(dir, attachment.SHA256)); err != nil {
		t.Fatal(err)
	}
}

func TestPutRejectsOversizeAndUnsafeName(t *testing.T) {
	store := New(t.TempDir())
	if _, err := store.Put(bytes.NewReader([]byte("12345")), 4, "hub", "a.png", "image/png"); err == nil {
		t.Fatal("oversize upload must fail")
	}
	if _, err := store.Put(bytes.NewReader([]byte("1234")), 10, "hub", "../a.png", "image/png"); err == nil {
		t.Fatal("path-like name must fail")
	}
}
