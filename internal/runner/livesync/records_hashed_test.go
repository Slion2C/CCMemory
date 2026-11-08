package livesync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// hashedLines mixes an empty line, multi-byte text, a line longer than the
// 64-byte head (index 3), and a tool line that must never be projected.
var hashedLines = []string{
	`{"user":"first"}`,
	``,
	`{"t":"中文 ü"}`,
	strings.Repeat("y", 200),
	`{"tool-output":true}`,
	`{"user":"last"}`,
}

func hashedJSONL(lines []string) string {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	return b.String()
}

func hashedSHA(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// hashedFile writes content to a temp file and returns it open for reading.
func hashedFile(t *testing.T, content string) (*os.File, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "r.jsonl")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f, path
}

// hashedSection is the bounded source a caller passes: bytes [from, size).
func hashedSection(t *testing.T, f *os.File, from int64) io.Reader {
	t.Helper()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	return io.NewSectionReader(f, from, info.Size()-from)
}

// hashedProof digests bytes [0, cut) of path with the production helper.
func hashedProof(t *testing.T, path string, cut, size int64) PrefixProof {
	t.Helper()
	proofs, err := PrefixDigestsForFile(context.Background(), path, []int64{cut}, size)
	if err != nil {
		t.Fatal(err)
	}
	return proofs[cut]
}

// TestHashedKnownPrefixResumesFromOffset reads records after a verified prefix.
// Each EndProof must describe exactly [0, EndOffset), and its state must resume.
func TestHashedKnownPrefixResumesFromOffset(t *testing.T) {
	content := hashedJSONL(hashedLines)
	f, path := hashedFile(t, content)
	cut := int64(len(hashedJSONL(hashedLines[:2])))
	prefix := hashedProof(t, path, cut, int64(len(content)))
	if prefix.SHA256 != hashedSHA([]byte(content[:cut])) {
		t.Fatal("fixture: prefix digest differs from independent sha256")
	}
	recs, err := ReadRawRecordsHashed(context.Background(), hashedSection(t, f, cut), cut, limits(), decodeAll, prefix)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != len(hashedLines)-2 || recs[0].Offset != cut {
		t.Fatalf("got %d records, first at offset %d; want %d records from %d", len(recs), recs[0].Offset, len(hashedLines)-2, cut)
	}
	for _, r := range recs {
		if r.RawHash != hashedSHA([]byte(content[r.Offset:r.EndOffset])) {
			t.Fatalf("record at %d: RawHash differs from sha256 of its bytes", r.Offset)
		}
		if r.EndProof == nil || r.EndProof.SHA256 != hashedSHA([]byte(content[:r.EndOffset])) {
			t.Fatalf("record ending at %d: EndProof must cover exactly [0,%d)", r.EndOffset, r.EndOffset)
		}
		h := sha256.New()
		if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(r.EndProof.Hasher); err != nil {
			t.Fatalf("state at %d: %v", r.EndOffset, err)
		}
		h.Write([]byte(content[r.EndOffset:]))
		if hex.EncodeToString(h.Sum(nil)) != hashedSHA([]byte(content)) {
			t.Fatalf("state at %d does not resume to the file digest", r.EndOffset)
		}
	}
	if !recs[1].Omitted || len(recs[1].Messages) != 0 {
		t.Fatal("the 200-byte line must be omitted and carry no messages")
	}
}

// TestHashedZeroPrefixMatchesLegacyReader requires the same record fields as
// ReadRawRecords on identical bytes. Only the hashed reader sets EndProof.
func TestHashedZeroPrefixMatchesLegacyReader(t *testing.T) {
	content := hashedJSONL(hashedLines)
	f, path := hashedFile(t, content)
	legacy, err := ReadRawRecords(context.Background(), path, 0, limits(), decodeAll)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadRawRecordsHashed(context.Background(), hashedSection(t, f, 0), 0, limits(), decodeAll, PrefixProof{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(legacy) || len(got) != len(hashedLines) {
		t.Fatalf("hashed %d records, legacy %d, want %d", len(got), len(legacy), len(hashedLines))
	}
	for i := range legacy {
		l, g := legacy[i], got[i]
		if l.Offset != g.Offset || l.EndOffset != g.EndOffset || l.RawHash != g.RawHash ||
			l.Omitted != g.Omitted || !bytes.Equal(l.Raw, g.Raw) || !reflect.DeepEqual(l.Messages, g.Messages) {
			t.Fatalf("record %d differs from legacy reader:\nlegacy %+v\nhashed %+v", i, l, g)
		}
		if l.EndProof != nil || g.EndProof == nil {
			t.Fatalf("record %d: only the hashed reader attaches EndProof", i)
		}
		if g.RawHash != hashedSHA([]byte(content[g.Offset:g.EndOffset])) {
			t.Fatalf("record %d: RawHash is not sha256 of its full bytes", i)
		}
	}
	omitted := got[3]
	if !omitted.Omitted || !bytes.Equal(omitted.Raw, []byte(content[omitted.Offset:omitted.Offset+int64(limits().HeadBytes)])) {
		t.Fatal("an omitted record must keep only the head bytes in Raw")
	}
}

// TestHashedIncompleteTailNeverAppears keeps a partial final line out of the
// records and out of every EndProof.
func TestHashedIncompleteTailNeverAppears(t *testing.T) {
	complete := hashedJSONL(hashedLines[:3])
	for _, tc := range []struct {
		content string
		n       int
	}{{complete + `{"partial":`, 3}, {`{"partial":`, 0}} {
		f, _ := hashedFile(t, tc.content)
		recs, err := ReadRawRecordsHashed(context.Background(), hashedSection(t, f, 0), 0, limits(), decodeAll, PrefixProof{})
		if err != nil || len(recs) != tc.n {
			t.Fatalf("records=%d err=%v, want %d complete records", len(recs), err, tc.n)
		}
		for _, r := range recs {
			if r.EndOffset > int64(len(complete)) || r.EndProof == nil || r.EndProof.SHA256 != hashedSHA([]byte(tc.content[:r.EndOffset])) {
				t.Fatalf("record ending at %d: proof must stop before the partial tail", r.EndOffset)
			}
		}
	}
}

// TestHashedInvalidPrefixNeverYieldsRecords covers prefix values that do not
// describe a verified prefix. Each must fail and return no records.
func TestHashedInvalidPrefixNeverYieldsRecords(t *testing.T) {
	content := hashedJSONL(hashedLines)
	f, path := hashedFile(t, content)
	size := int64(len(content))
	cut := int64(len(hashedJSONL(hashedLines[:2])))
	good := hashedProof(t, path, cut, size)
	flipped := PrefixProof{SHA256: hashedSHA([]byte("not the prefix")), Hasher: good.Hasher}
	cases := []struct {
		name  string
		from  int64
		proof PrefixProof
		want  error // nil accepts any error
	}{
		{"zero proof past offset zero", cut, PrefixProof{}, ErrPrefixInvalid},
		{"digest without state", cut, PrefixProof{SHA256: good.SHA256}, ErrPrefixInvalid},
		{"garbage binary state", cut, PrefixProof{SHA256: good.SHA256, Hasher: []byte{1, 2, 3}}, ErrPrefixInvalid},
		{"digest disagrees with state", cut, flipped, ErrPrefixInvalid},
		{"nonempty state at offset zero", 0, good, ErrPrefixInvalid},
		{"negative offset", -1, good, nil},
	}
	for _, tc := range cases {
		off := max(tc.from, 0)
		recs, err := ReadRawRecordsHashed(context.Background(), io.NewSectionReader(f, off, size-off), tc.from, limits(), decodeAll, tc.proof)
		if err == nil || recs != nil || (tc.want != nil && !errors.Is(err, tc.want)) {
			t.Fatalf("%s: err=%v records=%d, want error %v and no records", tc.name, err, len(recs), tc.want)
		}
	}
}

// hashedCancelReader cancels its context once the first 64 KiB fragment is read.
type hashedCancelReader struct {
	r      io.Reader
	cancel context.CancelFunc
	read   int64
}

func (c *hashedCancelReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += int64(n)
	if c.read >= 64<<10 {
		c.cancel()
	}
	return n, err
}

// TestHashedCancelInsideHugeOmittedRecordStopsEarly reads one 8 MiB line that is
// omitted from decoding. Cancellation must stop the read after a few fragments,
// not after the whole line has been hashed.
func TestHashedCancelInsideHugeOmittedRecordStopsEarly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const total = 8 << 20
	src := &hashedCancelReader{r: strings.NewReader(strings.Repeat("z", total) + "\n"), cancel: cancel}
	recs, err := ReadRawRecordsHashed(ctx, src, 0, limits(), decodeAll, PrefixProof{})
	if !errors.Is(err, context.Canceled) || recs != nil {
		t.Fatalf("err=%v records=%d, want context.Canceled and no records", err, len(recs))
	}
	if src.read > 4*(64<<10) {
		t.Fatalf("read %d of %d bytes after cancel; the context must be checked per 64 KiB fragment", src.read, total+1)
	}
}

// TestHashedSourceRecordJSONOmitsEndProof checks the JSON shape of SourceRecord.
// The proof and its hash state must never serialize.
func TestHashedSourceRecordJSONOmitsEndProof(t *testing.T) {
	content := hashedJSONL(hashedLines)
	f, path := hashedFile(t, content)
	cut := int64(len(hashedJSONL(hashedLines[:2])))
	prefix := hashedProof(t, path, cut, int64(len(content)))
	recs, err := ReadRawRecordsHashed(context.Background(), hashedSection(t, f, cut), cut, limits(), decodeAll, prefix)
	if err != nil || len(recs) == 0 {
		t.Fatalf("records=%d err=%v", len(recs), err)
	}
	wantKeys := map[string]bool{"Offset": true, "EndOffset": true, "RawHash": true, "Raw": true, "Omitted": true, "Messages": true}
	for _, r := range recs {
		if r.EndProof == nil || r.EndProof.SHA256 == r.RawHash {
			t.Fatal("fixture: EndProof must be set and must differ from RawHash")
		}
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		for k := range fields {
			if !wantKeys[k] {
				t.Fatalf("SourceRecord JSON gained field %q", k)
			}
		}
		s := string(raw)
		if strings.Contains(s, r.EndProof.SHA256) || strings.Contains(s, base64.StdEncoding.EncodeToString(r.EndProof.Hasher)) {
			t.Fatalf("record at %d leaks its prefix proof into JSON", r.Offset)
		}
	}
}
