package agentstate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func mustPolicy(t *testing.T, policy AttachmentPolicy) attachmentPolicy {
	t.Helper()
	resolved, err := resolveAttachmentPolicy(policy)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func TestAttachmentPolicyZeroValueIsInvalid(t *testing.T) {
	if _, err := resolveAttachmentPolicy(AttachmentPolicy{}); !errors.Is(err, ErrAttachmentPolicy) {
		t.Fatalf("zero policy error = %v", err)
	}
	if _, err := resolveAttachmentPolicy(AttachmentPolicy{MaxCount: 2}); !errors.Is(err, ErrAttachmentPolicy) {
		t.Fatalf("policy without roots error = %v", err)
	}
	if _, err := resolveAttachmentPolicy(AttachmentPolicy{AllowedRoots: []string{"relative"}}); !errors.Is(err, ErrAttachmentPolicy) {
		t.Fatalf("relative root error = %v", err)
	}
	root := t.TempDir()
	volumeRoot := filepath.VolumeName(root) + string(filepath.Separator)
	if _, err := resolveAttachmentPolicy(AttachmentPolicy{AllowedRoots: []string{volumeRoot}}); !errors.Is(err, ErrAttachmentPolicy) {
		t.Fatalf("volume root error = %v", err)
	}
	disabled, err := resolveAttachmentPolicy(AttachmentPolicy{Disabled: true})
	if err != nil || disabled.enabled {
		t.Fatalf("disabled policy = %+v, %v", disabled, err)
	}
	readOnly, err := resolveAttachmentPolicy(AttachmentPolicy{ReadOnly: true})
	if err != nil || !readOnly.enabled || !readOnly.readOnly || len(readOnly.roots) != 0 {
		t.Fatalf("read-only policy = %+v, %v", readOnly, err)
	}
	if readOnly.maxCount != DefaultMaxAttachments || readOnly.maxTotalBytes != DefaultMaxAttachmentTotalBytes {
		t.Fatalf("read-only defaults = %+v", readOnly)
	}
}

func TestAttachmentPolicyDefaultsAndRoots(t *testing.T) {
	root := t.TempDir()
	policy := mustPolicy(t, AttachmentPolicy{AllowedRoots: []string{root}})
	if policy.maxCount != DefaultMaxAttachments || policy.maxTotalBytes != DefaultMaxAttachmentTotalBytes ||
		policy.maxFileBytes != DefaultMaxAttachmentFileBytes || policy.maxDepth != DefaultMaxAttachmentDepth {
		t.Fatalf("defaults = %+v", policy)
	}
	if len(policy.roots) != 1 || !attachmentWithin(policy.roots[0], mustResolvePath(t, root)) {
		t.Fatalf("roots = %v", policy.roots)
	}
}

func mustResolvePath(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func writeAttachmentFile(t *testing.T, path string, data []byte) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAttachmentPolicyRejectsEscapeAndCredentials(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	writeAttachmentFile(t, filepath.Join(outside, "escape.png"), []byte("x"))
	policy := mustPolicy(t, AttachmentPolicy{AllowedRoots: []string{root}})

	cases := []struct {
		name string
		path string
		want error
	}{
		{"relative", "a.png", ErrAttachmentPolicy},
		{"outside", writeAttachmentFile(t, filepath.Join(outside, "a.png"), []byte("x")), ErrAttachmentPolicy},
		{"traversal", filepath.Join(root, "..", filepath.Base(outside), "escape.png"), ErrAttachmentPolicy},
		{"missing", filepath.Join(root, "missing.png"), ErrAttachmentMissing},
		{"directory", root, ErrAttachmentPolicy},
		{"ssh key", writeAttachmentFile(t, filepath.Join(root, ".ssh", "id_rsa"), []byte("private")), ErrAttachmentPolicy},
		{"aws credentials", writeAttachmentFile(t, filepath.Join(root, ".aws", "credentials"), []byte("private")), ErrAttachmentPolicy},
		{"gcloud", writeAttachmentFile(t, filepath.Join(root, ".config", "gcloud", "credentials.db"), []byte("private")), ErrAttachmentPolicy},
		{"claude auth", writeAttachmentFile(t, filepath.Join(root, ".claude", ".credentials.json"), []byte("private")), ErrAttachmentPolicy},
		{"codex auth", writeAttachmentFile(t, filepath.Join(root, ".codex", "auth.json"), []byte("private")), ErrAttachmentPolicy},
		{"native auth name", writeAttachmentFile(t, filepath.Join(root, "deep", "auth.json"), []byte("private")), ErrAttachmentPolicy},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, err := policy.checkAttachmentPath(tc.path); !errors.Is(err, tc.want) {
				t.Fatalf("checkAttachmentPath(%q) = %v, want %v", tc.name, err, tc.want)
			}
		})
	}
	ok := writeAttachmentFile(t, filepath.Join(root, "截图 1.png"), []byte("image"))
	if _, _, _, err := policy.checkAttachmentPath(ok); err != nil {
		t.Fatalf("regular attachment rejected: %v", err)
	}
}

func TestAttachmentPolicyRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	outside := writeAttachmentFile(t, filepath.Join(t.TempDir(), "secret.png"), []byte("outside"))
	link := filepath.Join(root, "link.png")
	if err := os.Symlink(outside, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation needs privileges: %v", err)
		}
		t.Skipf("symlinks unavailable: %v", err)
	}
	policy := mustPolicy(t, AttachmentPolicy{AllowedRoots: []string{root}})
	if _, _, _, err := policy.checkAttachmentPath(link); !errors.Is(err, ErrAttachmentPolicy) {
		t.Fatalf("symlink error = %v", err)
	}
}

func TestAttachmentPolicyDepthAndQuotas(t *testing.T) {
	root := t.TempDir()
	policy := mustPolicy(t, AttachmentPolicy{AllowedRoots: []string{root}, MaxDepth: 1})
	nested := writeAttachmentFile(t, filepath.Join(root, "deep", "a.png"), []byte("x"))
	if _, _, _, err := policy.checkAttachmentPath(nested); !errors.Is(err, ErrAttachmentPolicy) {
		t.Fatalf("depth error = %v", err)
	}

	small := mustPolicy(t, AttachmentPolicy{AllowedRoots: []string{root}, MaxFileBytes: 4})
	big := writeAttachmentFile(t, filepath.Join(root, "b.png"), []byte("too many bytes"))
	if _, err := small.snapshotAttachment(context.Background(), big); !errors.Is(err, ErrAttachmentTooLarge) {
		t.Fatalf("file quota error = %v", err)
	}
}

func TestSnapshotAttachmentHashesActualBytes(t *testing.T) {
	root := t.TempDir()
	policy := mustPolicy(t, AttachmentPolicy{AllowedRoots: []string{root}})
	data := []byte("attachment-bytes")
	path := writeAttachmentFile(t, filepath.Join(root, "音频.wav"), data)
	source, err := policy.snapshotAttachment(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(source.Snapshot)
	sum := sha256.Sum256(data)
	if source.Digest != hex.EncodeToString(sum[:]) || source.MIME != "audio/wav" || source.Ext != "wav" {
		t.Fatalf("source = %+v", source)
	}
	snapshot, err := os.ReadFile(source.Snapshot)
	if err != nil || !bytes.Equal(snapshot, data) {
		t.Fatalf("snapshot bytes differ: %v", err)
	}
	if err := policy.recheckAttachmentSource(context.Background(), source); err != nil {
		t.Fatalf("recheck = %v", err)
	}
	if err := os.WriteFile(path, []byte("changed bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := policy.recheckAttachmentSource(context.Background(), source); !errors.Is(err, ErrAttachmentChanged) {
		t.Fatalf("changed source error = %v", err)
	}
}

func TestSnapshotAttachmentRejectsHardlink(t *testing.T) {
	root := t.TempDir()
	policy := mustPolicy(t, AttachmentPolicy{AllowedRoots: []string{root}})
	path := writeAttachmentFile(t, filepath.Join(root, "a.png"), []byte("x"))
	link := filepath.Join(root, "b.png")
	if err := os.Link(path, link); err != nil {
		t.Skipf("hardlinks unavailable: %v", err)
	}
	if _, err := policy.snapshotAttachment(context.Background(), path); !errors.Is(err, ErrAttachmentPolicy) {
		t.Fatalf("hardlink error = %v", err)
	}
}

func TestJSONPointerFindAndPatch(t *testing.T) {
	record := []byte(`{"a":[{"path":"E:\\图片\\a.png"}],"b":{"c":1},"d":"keep"}`)
	span, value, found, err := FindJSONPointerString(record, "/a/0/path")
	if err != nil || !found || value != `E:\图片\a.png` {
		t.Fatalf("find = %v %q %v %v", span, value, found, err)
	}
	patched, err := PatchJSONPointerStrings(record, []AttachmentRewrite{
		{Record: 0, Pointer: "/a/0/path", SourceValue: `E:\图片\a.png`, TargetValue: "/target/attachments/a.png"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		A []struct {
			Path string `json:"path"`
		} `json:"a"`
	}
	if err := json.Unmarshal(patched, &decoded); err != nil || decoded.A[0].Path != "/target/attachments/a.png" {
		t.Fatalf("patched = %s, %v", patched, err)
	}
	if !bytes.Contains(patched, []byte(`"d":"keep"`)) || !bytes.Contains(patched, []byte(`"b":{"c":1}`)) {
		t.Fatalf("unrelated bytes changed: %s", patched)
	}
	if _, err := PatchJSONPointerStrings(record, []AttachmentRewrite{{Pointer: "/a/0/path", SourceValue: "other", TargetValue: "/x"}}); !errors.Is(err, ErrAttachmentRefMismatch) {
		t.Fatalf("source mismatch error = %v", err)
	}
	if _, err := PatchJSONPointerStrings(record, []AttachmentRewrite{{Pointer: "/a/9/path", SourceValue: "x", TargetValue: "/x"}}); !errors.Is(err, ErrAttachmentRefMismatch) {
		t.Fatalf("missing pointer error = %v", err)
	}
}

func TestJSONPointerEscaping(t *testing.T) {
	record := []byte(`{"a/b":{"c~d":"value"}}`)
	pointer := JSONPointer("a/b", "c~d")
	if pointer != "/a~1b/c~0d" {
		t.Fatalf("pointer = %q", pointer)
	}
	_, value, found, err := FindJSONPointerString(record, pointer)
	if err != nil || !found || value != "value" {
		t.Fatalf("escaped lookup = %q %v %v", value, found, err)
	}
	if err := ValidateJSONPointer("/a~2b"); err == nil {
		t.Fatal("invalid escape accepted")
	}
}

func TestAttachmentLogicalPathShape(t *testing.T) {
	const sessionID = "0b9f1c2e-1111-4222-8333-444455556666"
	digest := strings.Repeat("a", 64)
	path := attachmentLogicalPath(sessionID, digest, "png")
	if path != "attachments/"+sessionID+"/"+digest+".png" {
		t.Fatalf("path = %q", path)
	}
	mime, ext, ok := attachmentMIME("C:\\图片\\a.JPEG")
	if !ok || mime != "image/jpeg" || ext != "jpg" {
		t.Fatalf("mime = %q %q %v", mime, ext, ok)
	}
	if _, _, ok := attachmentMIME("a.exe"); ok {
		t.Fatal("unknown extension accepted")
	}
}
