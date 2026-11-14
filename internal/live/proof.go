package livesync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"agentrepo/internal/platform/atomicfile"
)

// A native transcript only grows by appending, so every channel (projection, delta,
// canonical) that trusts an acknowledged prefix has to prove it was not rewritten.
// Rehashing the whole prefix each round costs O(prefix) per channel. Proof makes the
// steady state O(samples)+O(increment) and closes the remaining gap with a
// budgeted background audit:
//
//   - a hash ladder of SHA-256 states lets a digest at a larger offset continue from
//     the nearest known one instead of from byte 0;
//   - sample blocks (file head, the tail of each registered entry, one block per
//     64 MiB of newly read range) are rehashed on every call as a cheap probe;
//   - AuditStep rehashes [0, target) a slice at a time, so even bytes no sample
//     covers are eventually verified.
//
// Accepted trade-off: an in-place rewrite that keeps size and identity and avoids
// every sample block is only found by the audit, which takes up to about one audit
// period. Everything else fails closed with ErrPrefixChanged.

const (
	// MaxLiveSourceBytes is the largest prefix the proof will vouch for.
	MaxLiveSourceBytes int64 = 8 << 30

	proofVersion      = 1
	proofLadderMax    = 16
	proofSamplesMax   = 32
	proofSampleLen    = 64 << 10
	proofSampleStride = 64 << 20
	proofChunk        = 1 << 20
)

var (
	// ErrPrefixChanged means the acknowledged prefix can no longer be proven
	// unchanged: a digest, sample, identity or length differs, or the proof is tainted.
	ErrPrefixChanged = errors.New("prefix_changed")
	// ErrSourceTooLarge means the prefix is beyond MaxLiveSourceBytes.
	ErrSourceTooLarge = errors.New("source_too_large")
	// ErrProofCorrupt means a stored proof is unreadable or inconsistent. It is
	// never dropped silently; Reset replaces it.
	ErrProofCorrupt = errors.New("前缀证明记录损坏")
	// ErrProofVersion means a stored proof was written in a format this build does not know.
	ErrProofVersion = errors.New("前缀证明记录版本不受支持")
)

// ProofEntry is the SHA-256 of [0, Offset) and the hash state at Offset, so a
// larger digest continues from it. Seq orders registrations for eviction.
type ProofEntry struct {
	Offset int64  `json:"offset"`
	SHA256 string `json:"sha256"`
	Hasher []byte `json:"hasher"`
	Seq    int64  `json:"seq"`
}

// ProofSample is the digest of one block, taken from the bytes in hand while that
// range was being read. Tail marks the block at the end of the most recently
// registered range; it is kept when samples are thinned.
type ProofSample struct {
	Offset int64  `json:"offset"`
	Len    int    `json:"len"`
	SHA256 string `json:"sha256"`
	Tail   bool   `json:"tail,omitempty"`
}

// ProofAudit is a background full-prefix check in progress. Pos and Hasher persist
// after every step, so a restart resumes instead of starting over.
type ProofAudit struct {
	Target    int64     `json:"target"`
	TargetSHA string    `json:"targetSha256"`
	Pos       int64     `json:"pos"`
	Hasher    []byte    `json:"hasher,omitempty"`
	StartedAt time.Time `json:"startedAt,omitzero"`
}

// Proof is the durable prefix proof of one native source. Identity is opaque to
// this package: any change to it means a different file. Tainted is final until Reset.
type Proof struct {
	Version     int           `json:"version"`
	Key         string        `json:"key"`
	Identity    string        `json:"identity,omitempty"`
	Ladder      []ProofEntry  `json:"ladder,omitempty"`
	Samples     []ProofSample `json:"samples,omitempty"`
	Audit       *ProofAudit   `json:"audit,omitempty"`
	AuditedAt   time.Time     `json:"auditedAt,omitzero"`
	Tainted     bool          `json:"tainted,omitempty"`
	TaintReason string        `json:"taintReason,omitempty"`
}

// ProofFile is the part of a native file the proof reads. Tests inject it to count bytes.
type ProofFile interface {
	io.ReaderAt
	io.Closer
	Stat() (os.FileInfo, error)
}

// ProofStore keeps one proof file per source key under Dir. It is not safe for
// concurrent use on the same key; the caller serializes access.
type ProofStore struct {
	Dir string
	// Open opens the native file. Nil means os.Open.
	Open func(path string) (ProofFile, error)
}

func (s ProofStore) path(key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(s.Dir, hex.EncodeToString(sum[:])+".json")
}

func (s ProofStore) open(path string) (ProofFile, error) {
	if s.Open != nil {
		return s.Open(path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// Load returns the proof for key. A missing file is an empty proof; a damaged or
// unknown-format one is an error, so a lost proof is never mistaken for a fresh start.
func (s ProofStore) Load(key string) (Proof, error) {
	raw, err := os.ReadFile(s.path(key))
	if errors.Is(err, os.ErrNotExist) {
		return Proof{Key: key}, nil
	}
	if err != nil {
		return Proof{}, err
	}
	var p Proof
	if err := json.Unmarshal(raw, &p); err != nil {
		return Proof{}, fmt.Errorf("%w：%v", ErrProofCorrupt, err)
	}
	if p.Version != proofVersion {
		return Proof{}, fmt.Errorf("%w：version %d", ErrProofVersion, p.Version)
	}
	if err := p.validate(key); err != nil {
		return Proof{}, err
	}
	return p, nil
}

// validate bounds everything later code allocates or indexes from stored values.
func (p Proof) validate(key string) error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%w：%s", ErrProofCorrupt, fmt.Sprintf(format, a...))
	}
	if p.Key != key {
		return bad("记录属于其他源")
	}
	if len(p.Ladder) > proofLadderMax || len(p.Samples) > proofSamplesMax {
		return bad("条目数量超过上限")
	}
	var prev int64
	for _, e := range p.Ladder {
		if e.Offset <= prev || e.Offset > MaxLiveSourceBytes || !proofHex(e.SHA256) || len(e.Hasher) == 0 {
			return bad("哈希梯条目 %d 无效", e.Offset)
		}
		prev = e.Offset
	}
	for _, sm := range p.Samples {
		if sm.Offset < 0 || sm.Offset > MaxLiveSourceBytes || sm.Len <= 0 || sm.Len > proofSampleLen || !proofHex(sm.SHA256) {
			return bad("采样块 %d 无效", sm.Offset)
		}
	}
	if a := p.Audit; a != nil {
		if a.Target <= 0 || a.Target > MaxLiveSourceBytes || a.Pos < 0 || a.Pos > a.Target || !proofHex(a.TargetSHA) || (a.Pos > 0 && len(a.Hasher) == 0) {
			return bad("审计游标无效")
		}
	}
	return nil
}

func proofHex(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// snapshot is the canonical encoding used to tell whether a state really changed.
func snapshot(p Proof) []byte {
	p.Version = proofVersion
	raw, _ := json.Marshal(p)
	return raw
}

// commit writes p atomically unless it encodes the same as before. A nil before
// forces the write.
func (s ProofStore) commit(before []byte, p *Proof) error {
	p.Version = proofVersion
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if before != nil && bytes.Equal(before, raw) {
		return nil
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	return atomicfile.Write(s.path(p.Key), raw)
}

// Reset starts a new proof for key bound to identity. It does not read the old
// file's content, so it also replaces a damaged or unknown-format one.
func (s ProofStore) Reset(key, identity string) error {
	var before []byte
	if old, err := s.Load(key); err == nil {
		before = snapshot(old)
	}
	return s.commit(before, &Proof{Key: key, Identity: identity})
}

// Check is an experimental sampled consistency check, NOT a strict prefix proof.
// It compares claimedSHA against cached/continued hash state after probing the
// sample blocks. An unsampled rewrite may pass until AuditStep detects it. Do not
// use it to authorize live cursors or canonical history; those paths must retain
// their full-prefix verification. The empty prefix always holds. This draft has
// no production caller.
func (s ProofStore) Check(ctx context.Context, key, path, identity string, offset int64, claimedSHA string) error {
	if offset == 0 {
		return nil
	}
	_, err := s.prove(ctx, key, path, identity, offset, &claimedSHA)
	return err
}

// DigestAt returns the SHA-256 of [0, x) and the hash state at x, and registers
// them on the ladder so later calls continue from x.
func (s ProofStore) DigestAt(ctx context.Context, key, path, identity string, x int64) (string, []byte, error) {
	if x == 0 {
		h := sha256.New()
		state, err := h.(encoding.BinaryMarshaler).MarshalBinary()
		if err != nil {
			return "", nil, err
		}
		return sumHex(h), state, nil
	}
	e, err := s.prove(ctx, key, path, identity, x, nil)
	if err != nil {
		return "", nil, err
	}
	return e.SHA256, append([]byte(nil), e.Hasher...), nil
}

// prove returns the ladder entry at x, creating it when missing. With a claim the
// computed digest must equal it. Nothing is written unless the state changed.
func (s ProofStore) prove(ctx context.Context, key, path, identity string, x int64, claim *string) (ProofEntry, error) {
	if x < 0 {
		return ProofEntry{}, fmt.Errorf("%w：偏移量为负", ErrPrefixChanged)
	}
	if x > MaxLiveSourceBytes {
		return ProofEntry{}, ErrSourceTooLarge
	}
	p, err := s.Load(key)
	if err != nil {
		return ProofEntry{}, err
	}
	before := snapshot(p)
	if err := p.admit(identity); err != nil {
		return ProofEntry{}, err
	}
	hit, best := -1, -1
	for i, e := range p.Ladder {
		if e.Offset == x {
			hit = i
		} else if e.Offset < x {
			best = i
		}
	}
	if hit >= 0 && claim != nil && p.Ladder[hit].SHA256 != *claim {
		return ProofEntry{}, fmt.Errorf("%w：偏移 %d 的摘要与已登记的不同", ErrPrefixChanged, x)
	}
	f, err := s.open(path)
	if err != nil {
		return ProofEntry{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return ProofEntry{}, err
	}
	if info.Size() < x {
		return ProofEntry{}, fmt.Errorf("%w：原生文件短于 %d 字节", ErrPrefixChanged, x)
	}
	// The probe also guards the extension below: a continued hash trusts the stored
	// state, so rewritten history before the ladder entry is only visible here.
	if err := probeSamples(ctx, f, p.Samples); err != nil {
		return ProofEntry{}, err
	}
	if hit >= 0 {
		e := p.Ladder[hit]
		if p.Identity == "" {
			p.Identity = identity
		}
		return e, s.commit(before, &p)
	}

	h, from := sha256.New(), int64(0)
	if best >= 0 {
		e := p.Ladder[best]
		if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(e.Hasher); err != nil {
			return ProofEntry{}, fmt.Errorf("%w：哈希状态无效：%v", ErrProofCorrupt, err)
		}
		from = e.Offset
	}
	specs := planSamples(from, x)
	if err := streamRange(ctx, f, h, from, x, specs); err != nil {
		return ProofEntry{}, err
	}
	sum := sumHex(h)
	if claim != nil && sum != *claim {
		return ProofEntry{}, fmt.Errorf("%w：偏移 %d 的摘要与声明不符", ErrPrefixChanged, x)
	}
	state, err := h.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		return ProofEntry{}, err
	}
	entry := ProofEntry{Offset: x, SHA256: sum, Hasher: state}
	entry.Seq = p.register(entry)
	if err := p.addSamples(specs); err != nil {
		return ProofEntry{}, err
	}
	if p.Identity == "" {
		p.Identity = identity
	}
	return entry, s.commit(before, &p)
}

// admit rejects a tainted proof or a different file identity.
func (p Proof) admit(identity string) error {
	if p.Tainted {
		return fmt.Errorf("%w：证明已污染（%s）", ErrPrefixChanged, p.TaintReason)
	}
	if p.Identity != "" && p.Identity != identity {
		return fmt.Errorf("%w：文件身份已变化", ErrPrefixChanged)
	}
	return nil
}

// register adds e to the ladder, keeping it sorted by offset and within its
// capacity. When full it drops the oldest registration that is not the largest
// offset, since the largest entry is the one most likely to be continued.
func (p *Proof) register(e ProofEntry) int64 {
	e.Seq = 1
	for _, x := range p.Ladder {
		if x.Seq >= e.Seq {
			e.Seq = x.Seq + 1
		}
	}
	ladder := make([]ProofEntry, 0, len(p.Ladder)+1)
	for _, x := range p.Ladder {
		if x.Offset != e.Offset {
			ladder = append(ladder, x)
		}
	}
	ladder = append(ladder, e)
	sort.Slice(ladder, func(i, j int) bool { return ladder[i].Offset < ladder[j].Offset })
	for len(ladder) > proofLadderMax {
		victim := -1
		for i := 0; i < len(ladder)-1; i++ {
			if victim < 0 || ladder[i].Seq < ladder[victim].Seq {
				victim = i
			}
		}
		ladder = append(ladder[:victim], ladder[victim+1:]...)
	}
	p.Ladder = ladder
	return e.Seq
}

// addSamples merges the blocks hashed during one read. Only the newest tail keeps
// its flag. A block that repeats a known range must have the same digest, otherwise
// the file changed under the proof.
func (p *Proof) addSamples(specs []*sampleSpec) error {
	for _, sp := range specs {
		if sp.tail {
			for i := range p.Samples {
				p.Samples[i].Tail = false
			}
			break
		}
	}
	for _, sp := range specs {
		sum := sumHex(sp.h)
		found := false
		for i := range p.Samples {
			if p.Samples[i].Offset != sp.off || p.Samples[i].Len != sp.n {
				continue
			}
			if p.Samples[i].SHA256 != sum {
				return fmt.Errorf("%w：采样块 %d 的摘要与已登记的不同", ErrPrefixChanged, sp.off)
			}
			p.Samples[i].Tail = p.Samples[i].Tail || sp.tail
			found = true
			break
		}
		if !found {
			p.Samples = append(p.Samples, ProofSample{Offset: sp.off, Len: sp.n, SHA256: sum, Tail: sp.tail})
		}
	}
	p.Samples = capSamples(p.Samples)
	return nil
}

// capSamples keeps at most proofSamplesMax samples. The head block (offset 0, the
// longest one) and the newest tail always stay; the rest is thinned evenly by position.
func capSamples(in []ProofSample) []ProofSample {
	sort.Slice(in, func(i, j int) bool {
		if in[i].Offset != in[j].Offset {
			return in[i].Offset < in[j].Offset
		}
		return in[i].Len < in[j].Len
	})
	if len(in) <= proofSamplesMax {
		return in
	}
	head, tail := -1, -1
	for i, sm := range in {
		if sm.Offset == 0 && (head < 0 || sm.Len > in[head].Len) {
			head = i
		}
		if sm.Tail {
			tail = i
		}
	}
	var rest []int
	for i := range in {
		if i != head && i != tail {
			rest = append(rest, i)
		}
	}
	slots := proofSamplesMax
	if head >= 0 {
		slots--
	}
	if tail >= 0 && tail != head {
		slots--
	}
	keep := map[int]bool{}
	if head >= 0 {
		keep[head] = true
	}
	if tail >= 0 {
		keep[tail] = true
	}
	// len(rest) > slots here, and the step (len-1)/(slots-1) is above 1, so the
	// picks are distinct and include both ends.
	for i := 0; i < slots; i++ {
		idx := len(rest) - 1
		if slots > 1 {
			idx = i * (len(rest) - 1) / (slots - 1)
		}
		keep[rest[idx]] = true
	}
	out := make([]ProofSample, 0, proofSamplesMax)
	for i, sm := range in {
		if !keep[i] {
			continue
		}
		sm.Tail = sm.Tail && i == tail
		out = append(out, sm)
	}
	return out
}

// sampleSpec is a block whose digest is accumulated while its range streams past.
type sampleSpec struct {
	off  int64
	n    int
	tail bool
	h    hash.Hash
}

// planSamples chooses the blocks for reading [from, to): the file head when the
// read starts at 0, every 64 MiB stride that lies fully inside the range, and the
// tail. The tail is clipped to the range because only bytes in hand can be hashed
// as part of this read.
func planSamples(from, to int64) []*sampleSpec {
	var out []*sampleSpec
	add := func(off, n int64, tail bool) {
		if n <= 0 {
			return
		}
		for _, sp := range out {
			if sp.off == off && int64(sp.n) == n {
				sp.tail = sp.tail || tail
				return
			}
		}
		out = append(out, &sampleSpec{off: off, n: int(n), tail: tail, h: sha256.New()})
	}
	if from == 0 && to >= proofSampleLen {
		add(0, proofSampleLen, false)
	}
	m := int64(proofSampleStride)
	if from > m {
		m = (from + proofSampleStride - 1) / proofSampleStride * proofSampleStride
	}
	for ; m+proofSampleLen <= to; m += proofSampleStride {
		add(m, proofSampleLen, false)
	}
	start := max(to-proofSampleLen, from)
	add(start, to-start, true)
	sort.Slice(out, func(i, j int) bool { return out[i].off < out[j].off })
	return out
}

// streamRange hashes [from, to) in 1 MiB blocks into h and feeds each planned
// sample the part of every block that overlaps it. The context is checked between blocks.
func streamRange(ctx context.Context, f io.ReaderAt, h hash.Hash, from, to int64, specs []*sampleSpec) error {
	buf := make([]byte, proofChunk)
	for pos := from; pos < to; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(int64(len(buf)), to-pos)
		chunk := buf[:n]
		if err := readFull(f, chunk, pos); err != nil {
			return err
		}
		h.Write(chunk)
		end := pos + n
		for _, sp := range specs {
			lo, hi := max(sp.off, pos), min(sp.off+int64(sp.n), end)
			if lo < hi {
				sp.h.Write(chunk[lo-pos : hi-pos])
			}
		}
		pos = end
	}
	return nil
}

// probeSamples rehashes every stored sample block from the file as it is now.
func probeSamples(ctx context.Context, f io.ReaderAt, samples []ProofSample) error {
	if len(samples) == 0 {
		return nil
	}
	buf := make([]byte, proofSampleLen)
	for _, sm := range samples {
		if err := ctx.Err(); err != nil {
			return err
		}
		block := buf[:sm.Len]
		if err := readFull(f, block, sm.Offset); err != nil {
			return err
		}
		sum := sha256.Sum256(block)
		if hex.EncodeToString(sum[:]) != sm.SHA256 {
			return fmt.Errorf("%w：采样块 %d 已变化", ErrPrefixChanged, sm.Offset)
		}
	}
	return nil
}

// readFull fills b from off. A source that ends early means the file shrank under
// a range that was already read once, which counts as a changed prefix.
func readFull(f io.ReaderAt, b []byte, off int64) error {
	n, err := f.ReadAt(b, off)
	if n == len(b) {
		return nil
	}
	if err == nil || errors.Is(err, io.EOF) {
		return fmt.Errorf("%w：原生文件短于已登记范围", ErrPrefixChanged)
	}
	return err
}

// AuditStep advances the background audit by at most maxBytes. A new audit starts
// when none is running and the last one finished at least interval ago (never
// audited counts as due); it pins the largest ladder entry as its target. Progress
// is saved after every step, including a cancelled one. It reports whether this
// call finished a full audit. interval <= 0, maxBytes <= 0 or an empty ladder
// do nothing.
//
// A digest that differs from the target, a file shorter than the target or a changed
// identity taint the proof: ErrPrefixChanged now, and from Check until Reset.
func (s ProofStore) AuditStep(ctx context.Context, key, path, identity string, now time.Time, interval time.Duration, maxBytes int64) (bool, error) {
	if interval <= 0 || maxBytes <= 0 {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	p, err := s.Load(key)
	if err != nil {
		return false, err
	}
	if p.Tainted {
		return false, fmt.Errorf("%w：证明已污染（%s）", ErrPrefixChanged, p.TaintReason)
	}
	if len(p.Ladder) == 0 {
		return false, nil
	}
	before := snapshot(p)
	if p.Audit == nil {
		if !p.AuditedAt.IsZero() && now.Sub(p.AuditedAt) < interval {
			return false, nil
		}
		top := p.Ladder[len(p.Ladder)-1]
		p.Audit = &ProofAudit{Target: top.Offset, TargetSHA: top.SHA256, StartedAt: now}
	}
	a := p.Audit
	if p.Identity != "" && p.Identity != identity {
		return false, s.taint(before, &p, "audit-identity")
	}
	f, err := s.open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if info.Size() < a.Target {
		return false, s.taint(before, &p, "audit-short")
	}
	h := sha256.New()
	if a.Pos > 0 {
		if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(a.Hasher); err != nil {
			return false, fmt.Errorf("%w：审计哈希状态无效：%v", ErrProofCorrupt, err)
		}
	}
	var stopped error
	buf := make([]byte, proofChunk)
	for budget := maxBytes; a.Pos < a.Target && budget > 0; {
		if err := ctx.Err(); err != nil {
			stopped = err
			break
		}
		n := min(int64(len(buf)), a.Target-a.Pos, budget)
		if err := readFull(f, buf[:n], a.Pos); err != nil {
			if errors.Is(err, ErrPrefixChanged) {
				return false, s.taint(before, &p, "audit-short")
			}
			stopped = err
			break
		}
		h.Write(buf[:n])
		a.Pos += n
		budget -= n
	}
	if a.Pos > 0 {
		state, err := h.(encoding.BinaryMarshaler).MarshalBinary()
		if err != nil {
			return false, err
		}
		a.Hasher = state
	}
	completed := false
	if stopped == nil && a.Pos == a.Target {
		if sumHex(h) != a.TargetSHA {
			return false, s.taint(before, &p, "audit-mismatch")
		}
		p.Audit, p.AuditedAt, completed = nil, now, true
	}
	// Progress made before a cancel or read error is kept, so the next step resumes there.
	if err := s.commit(before, &p); err != nil {
		return false, err
	}
	return completed, stopped
}

// taint marks the proof unusable until Reset and returns ErrPrefixChanged. A failed
// write is reported together with it.
func (s ProofStore) taint(before []byte, p *Proof, reason string) error {
	p.Tainted, p.TaintReason, p.Audit = true, reason, nil
	changed := fmt.Errorf("%w：%s", ErrPrefixChanged, reason)
	if err := s.commit(before, p); err != nil {
		return errors.Join(changed, err)
	}
	return changed
}
