package checkpointengine_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/checkpointengine"
)

// redactObjectsDir lays out the content-addressed objects directory RedactFiles
// expects and returns the path function the production caller uses.
func redactObjectsDir(t *testing.T) (string, func(string) string) {
	t.Helper()
	dir := t.TempDir()
	return dir, func(digest string) string { return filepath.Join(dir, digest) }
}

func digestOf(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// writeRedactObject stores one frozen object and returns its digest.
func writeRedactObject(t *testing.T, path func(string) string, raw []byte) string {
	t.Helper()
	digest := digestOf(raw)
	if err := os.WriteFile(path(digest), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return digest
}

// referenceRedact is the previous whole-file algorithm, kept as the oracle for
// the streaming implementation. It is intentionally the slow in-memory form.
func referenceRedact(t *testing.T, raw []byte) ([]byte, int) {
	t.Helper()
	var out bytes.Buffer
	total := 0
	lineNo := 0
	for len(raw) > 0 {
		line, rest, lf := bytes.Cut(raw, []byte("\n"))
		lineNo++
		redacted, n, err := checkpointengine.RedactRecord(line)
		if err != nil {
			t.Fatalf("reference redaction of line %d: %v", lineNo, err)
		}
		out.Write(redacted)
		if lf {
			out.WriteByte('\n')
		}
		total += n
		raw = rest
	}
	return out.Bytes(), total
}

// largeTranscript builds thousands of records so the test exercises the
// streaming path rather than a handful of lines. Every fifth record carries a
// credential; the others are ordinary content (including multi-byte text) that
// must survive byte for byte.
func largeTranscript(lines int, secret string) []byte {
	var out bytes.Buffer
	for i := 0; i < lines; i++ {
		switch i % 5 {
		case 0:
			fmt.Fprintf(&out, `{"i":%d,"text":"Authorization: Bearer %s"}`, i, secret)
		case 1:
			fmt.Fprintf(&out, `{"i":%d,"text":"<div class=\"panel\">a && b</div>"}`, i)
		case 2:
			fmt.Fprintf(&out, `{"i":%d,"text":"中文内容保持原样"}`, i)
		case 3:
			fmt.Fprintf(&out, `{"i":%d,"text":"plain line with no credential"}`, i)
		default:
			fmt.Fprintf(&out, `{"i":%d,"text":"a && b <T> generic code"}`, i)
		}
		if i != lines-1 {
			out.WriteByte('\n')
		}
	}
	return out.Bytes()
}

// TestRedactFilesStreamsLargeTranscriptConsistently pins P2-5: a transcript is
// redacted one buffered line at a time and must produce exactly the bytes the
// previous whole-file algorithm produced, with every record boundary preserved.
func TestRedactFilesStreamsLargeTranscriptConsistently(t *testing.T) {
	secret := "sk-abcdefghijklmnopqrstuvwxyz123456789"
	for _, kind := range []string{agentstate.KindTranscript, agentstate.KindSubagentTranscript, "history-base"} {
		for _, trailingNewline := range []bool{true, false} {
			name := fmt.Sprintf("%s/trailing-%t", kind, trailingNewline)
			t.Run(name, func(t *testing.T) {
				dir, path := redactObjectsDir(t)
				raw := largeTranscript(3000, secret)
				if trailingNewline {
					raw = append(raw, '\n')
				}
				originalDigest := writeRedactObject(t, path, raw)
				manifest := &agentstate.Manifest{Files: []agentstate.File{{
					Path: "project/transcript.jsonl", Kind: kind, SHA256: originalDigest,
				}}}

				count, err := checkpointengine.RedactFiles(manifest, path)
				if err != nil {
					t.Fatalf("RedactFiles: %v", err)
				}
				if count == 0 {
					t.Fatal("no credential was reported for a transcript containing secrets")
				}
				gotDigest := manifest.Files[0].SHA256
				if gotDigest == originalDigest {
					t.Fatal("the manifest still names the unredacted object")
				}
				got, err := os.ReadFile(path(gotDigest))
				if err != nil {
					t.Fatalf("read redacted object: %v", err)
				}
				want, wantCount := referenceRedact(t, raw)
				if !bytes.Equal(got, want) {
					t.Fatalf("streamed redaction differs from the record oracle (%d vs %d bytes)", len(got), len(want))
				}
				if count != wantCount {
					t.Fatalf("redaction count = %d, want %d", count, wantCount)
				}
				if bytes.Contains(got, []byte(secret)) {
					t.Fatal("credential survived streamed redaction")
				}
				if gotLines, wantLines := bytes.Count(got, []byte("\n")), bytes.Count(raw, []byte("\n")); gotLines != wantLines {
					t.Fatalf("record boundaries changed: newlines %d -> %d", wantLines, gotLines)
				}
				// history_base byte offsets require every record to keep its width.
				sourceLines := bytes.Split(raw, []byte("\n"))
				gotLines := bytes.Split(got, []byte("\n"))
				if len(sourceLines) != len(gotLines) {
					t.Fatalf("line count changed: %d -> %d", len(sourceLines), len(gotLines))
				}
				for i := range sourceLines {
					if len(sourceLines[i]) != len(gotLines[i]) {
						t.Fatalf("line %d width changed: %d -> %d", i+1, len(sourceLines[i]), len(gotLines[i]))
					}
				}
				// Only the redacted object and its unchanged source exist; no
				// temporary file leaked.
				entries, err := os.ReadDir(dir)
				if err != nil {
					t.Fatal(err)
				}
				if len(entries) != 2 {
					t.Fatalf("object directory has %d entries, want source+redacted only", len(entries))
				}
				if runtime.GOOS != "windows" {
					info, err := os.Stat(path(gotDigest))
					if err != nil {
						t.Fatal(err)
					}
					if perm := info.Mode().Perm(); perm != 0o600 {
						t.Fatalf("redacted object permission = %o, want 600", perm)
					}
				}
			})
		}
	}
}

// TestRedactFilesLeavesUnchangedTranscriptObjectAlone proves the streaming path
// removes its temporary copy when no record changed and the original object
// stays the only file.
func TestRedactFilesLeavesUnchangedTranscriptObjectAlone(t *testing.T) {
	dir, path := redactObjectsDir(t)
	var raw bytes.Buffer
	for i := 0; i < 2000; i++ {
		fmt.Fprintf(&raw, `{"i":%d,"text":"ordinary content %d"}`, i, i)
		if i != 1999 {
			raw.WriteByte('\n')
		}
	}
	originalDigest := writeRedactObject(t, path, raw.Bytes())
	manifest := &agentstate.Manifest{Files: []agentstate.File{{
		Path: "project/transcript.jsonl", Kind: agentstate.KindTranscript, SHA256: originalDigest,
	}}}

	count, err := checkpointengine.RedactFiles(manifest, path)
	if err != nil {
		t.Fatalf("RedactFiles: %v", err)
	}
	if count != 0 {
		t.Fatalf("count = %d, want 0", count)
	}
	if manifest.Files[0].SHA256 != originalDigest {
		t.Fatal("unchanged transcript was rewritten")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != originalDigest {
		t.Fatalf("unchanged transcript left extra files: %v", entryNames(entries))
	}
}

// TestRedactFilesCleansTemporaryFileOnRecordError pins failure cleanup: a bad
// record stops the pass and no partial temporary file is left beside the
// objects.
func TestRedactFilesCleansTemporaryFileOnRecordError(t *testing.T) {
	dir, path := redactObjectsDir(t)
	raw := []byte(`{"i":1,"text":"Authorization: Bearer sk-abcdefghijklmnopqrstuvwxyz123456789"}` + "\n" + `not-json`)
	originalDigest := writeRedactObject(t, path, raw)
	manifest := &agentstate.Manifest{Files: []agentstate.File{{
		Path: "project/transcript.jsonl", Kind: agentstate.KindTranscript, SHA256: originalDigest,
	}}}
	_, err := checkpointengine.RedactFiles(manifest, path)
	if err == nil || !strings.Contains(err.Error(), "project/transcript.jsonl:2") {
		t.Fatalf("error = %v, want record 2 of the transcript", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != originalDigest {
		t.Fatalf("failed redaction left files behind: %v", entryNames(entries))
	}
}

func TestRedactFilesPreservesBinaryOpaquePackageAndRejectsNonOpaqueBinary(t *testing.T) {
	_, path := redactObjectsDir(t)
	binaryPayload := []byte{0xff, 0xfe, 0x00, 0x01, 'S', 'Q', 'L', 'i', 't', 'e'}
	digest := writeRedactObject(t, path, binaryPayload)

	opaqueManifest := &agentstate.Manifest{Files: []agentstate.File{{
		Path: "package.tar", Kind: agentstate.KindOpaque, SHA256: digest,
	}}}
	count, err := checkpointengine.RedactFiles(opaqueManifest, path)
	if err != nil {
		t.Fatalf("RedactFiles(KindOpaque binary) = %v, want nil", err)
	}
	if count != 0 || opaqueManifest.Files[0].SHA256 != digest {
		t.Fatalf("opaque binary modified: count=%d sha=%s want %s", count, opaqueManifest.Files[0].SHA256, digest)
	}

	companionManifest := &agentstate.Manifest{Files: []agentstate.File{{
		Path: "sidecar.bin", Kind: agentstate.KindCompanion, SHA256: digest,
	}}}
	if _, err := checkpointengine.RedactFiles(companionManifest, path); err == nil || !strings.Contains(err.Error(), "原生文件编码无法安全脱敏") {
		t.Fatalf("RedactFiles(KindCompanion binary) err = %v, want encoding rejection", err)
	}
}

func entryNames(entries []os.DirEntry) []string {
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}
