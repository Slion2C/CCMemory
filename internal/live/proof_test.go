package livesync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// proof_test.go pins what ProofStore does today. ProofStore is a sampled probe plus a
// background audit. It is not a strict proof of the whole prefix on every call. The
// test named SampledLimitation asserts the current accept on purpose, so it has to be
// rewritten when a strict verification path replaces the probe. Nothing here uses size
// or mtime as identity. Identity is the opaque string the caller passes.

const proofMiB = 1 << 20

const proofKey = "native:key-1"

// proofBytes returns n deterministic bytes. A wrong offset or chunk boundary changes
// the digest, so a digest test catches it.
func proofBytes(n int, seed byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((i*131)>>3) ^ byte(i>>10) ^ seed
	}
	return b
}

// proofSHA is the reference digest, computed with crypto/sha256 directly.
func proofSHA(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func proofNativeFile(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "native.jsonl")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func proofStoreAt(t *testing.T) ProofStore {
	t.Helper()
	return ProofStore{Dir: t.TempDir()}
}

// TestProofDigestAtMatchesSHA256AcrossChunkBoundary checks that DigestAt equals
// crypto/sha256 of the prefix at offsets on both sides of the 1 MiB read chunk. It runs
// the offsets ascending (continuing from the ladder) and descending (each offset
// computed from an earlier or zero start).
func TestProofDigestAtMatchesSHA256AcrossChunkBoundary(t *testing.T) {
	data := proofBytes(3*proofMiB+17, 0x5a)
	path := proofNativeFile(t, data)
	ascending := []int64{0, 1, 64 << 10, proofMiB - 1, proofMiB, proofMiB + 1, 2*proofMiB + 5, int64(len(data))}
	descending := make([]int64, len(ascending))
	for i, x := range ascending {
		descending[len(ascending)-1-i] = x
	}
	for _, run := range []struct {
		name  string
		order []int64
	}{{"ascending", ascending}, {"descending", descending}} {
		t.Run(run.name, func(t *testing.T) {
			ctx := context.Background()
			store := proofStoreAt(t)
			if err := store.Reset(proofKey, "id-A"); err != nil {
				t.Fatal(err)
			}
			for _, x := range run.order {
				sum, state, err := store.DigestAt(ctx, proofKey, path, "id-A", x)
				if err != nil {
					t.Fatalf("offset %d: %v", x, err)
				}
				if want := proofSHA(data[:x]); sum != want {
					t.Fatalf("offset %d: digest %s, want %s", x, sum, want)
				}
				if len(state) == 0 {
					t.Fatalf("offset %d: DigestAt returned no hash state", x)
				}
			}
		})
	}
}

// TestSampledLimitationUnsampledRewriteAcceptedUntilAudit pins a known gap. It is not a
// guarantee. A byte inside a registered prefix that no sample block covers is rewritten
// with the same path and the same identity string. Check accepts the old claim on the
// cached path (one probe of the sample blocks) and on the extension path (the stored hash
// state plus the new bytes). Only AuditStep reads the rewritten byte. It taints the proof,
// and the taint lasts until Reset. A passing Check does not show that [0, offset) still
// matches its digest.
func TestSampledLimitationUnsampledRewriteAcceptedUntilAudit(t *testing.T) {
	ctx := context.Background()
	const total = 3 * proofMiB
	const hole = proofMiB
	data := proofBytes(total, 0x11)
	path := proofNativeFile(t, data)
	store := proofStoreAt(t)
	if err := store.Reset(proofKey, "id-A"); err != nil {
		t.Fatal(err)
	}
	claim, _, err := store.DigestAt(ctx, proofKey, path, "id-A", total)
	if err != nil {
		t.Fatal(err)
	}
	if claim != proofSHA(data) {
		t.Fatal("setup digest is not the SHA-256 of the file")
	}

	// Fixture guard: the rewritten byte must lie outside every stored sample block.
	p, err := store.Load(proofKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, sm := range p.Samples {
		if sm.Offset <= hole && hole < sm.Offset+int64(sm.Len) {
			t.Fatalf("fixture: sample at %d covers the rewritten byte %d", sm.Offset, hole)
		}
	}

	rewritten := append([]byte(nil), data...)
	rewritten[hole] ^= 0xff
	if err := os.WriteFile(path, rewritten, 0o600); err != nil {
		t.Fatal(err)
	}
	if proofSHA(rewritten[:total]) == claim {
		t.Fatal("fixture: the rewrite did not change the prefix digest")
	}

	// Cached path: the offset is already on the ladder, so Check only probes samples.
	if err := store.Check(ctx, proofKey, path, "id-A", total, claim); err != nil {
		t.Fatalf("SampledLimitation cached path: Check rejected the old claim: %v", err)
	}

	// Extension path: 4 KiB appended after the rewritten prefix. The claim is the digest
	// of the original bytes plus the same 4 KiB. The continued hash matches it, even
	// though the current file does not match it.
	extra := proofBytes(4096, 0x22)
	grown := append(append([]byte(nil), rewritten...), extra...)
	extended := append(append([]byte(nil), data...), extra...)
	if err := os.WriteFile(path, grown, 0o600); err != nil {
		t.Fatal(err)
	}
	if proofSHA(grown) == proofSHA(extended) {
		t.Fatal("fixture: the extended file still matches the claim")
	}
	if err := store.Check(ctx, proofKey, path, "id-A", total+4096, proofSHA(extended)); err != nil {
		t.Fatalf("SampledLimitation extension path: Check rejected the old claim: %v", err)
	}

	// Only AuditStep reads the whole target range. The audit is also the only call that
	// taints the proof.
	now := time.Date(2026, 11, 6, 9, 30, 0, 0, time.UTC)
	var auditErr error
	for step := 0; step < 16; step++ {
		done, err := store.AuditStep(ctx, proofKey, path, "id-A", now, time.Hour, proofMiB)
		if done {
			t.Fatal("audit completed on a rewritten prefix")
		}
		if err != nil {
			auditErr = err
			break
		}
	}
	if !errors.Is(auditErr, ErrPrefixChanged) {
		t.Fatalf("audit error = %v, want ErrPrefixChanged", auditErr)
	}
	p, err = store.Load(proofKey)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Tainted || p.TaintReason != "audit-mismatch" {
		t.Fatalf("proof after audit: tainted=%v reason=%q, want audit-mismatch", p.Tainted, p.TaintReason)
	}

	// The taint lasts until Reset, even for the claim that Check accepted before.
	if err := store.Check(ctx, proofKey, path, "id-A", total, claim); !errors.Is(err, ErrPrefixChanged) {
		t.Fatalf("tainted proof: Check err = %v, want ErrPrefixChanged", err)
	}
	if err := store.Reset(proofKey, "id-A"); err != nil {
		t.Fatal(err)
	}
	// After Reset the proof starts from the bytes on disk. The old claim now fails, and
	// the digest of the current prefix passes.
	if err := store.Check(ctx, proofKey, path, "id-A", total, claim); !errors.Is(err, ErrPrefixChanged) {
		t.Fatalf("after Reset, old claim: err = %v, want ErrPrefixChanged", err)
	}
	if err := store.Check(ctx, proofKey, path, "id-A", total, proofSHA(rewritten)); err != nil {
		t.Fatalf("after Reset, current prefix digest: %v", err)
	}
}

// TestProofIdentityMismatchRefusesWithoutTaint checks that a different identity string is
// refused before the file is read. Check and DigestAt do not taint on a mismatch, so the
// same identity still passes afterwards. AuditStep treats a mismatch as a change and
// taints the proof.
func TestProofIdentityMismatchRefusesWithoutTaint(t *testing.T) {
	ctx := context.Background()
	data := proofBytes(proofMiB+3, 0x33)
	path := proofNativeFile(t, data)
	store := proofStoreAt(t)
	if err := store.Reset(proofKey, "id-A"); err != nil {
		t.Fatal(err)
	}
	claim, _, err := store.DigestAt(ctx, proofKey, path, "id-A", int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Check(ctx, proofKey, path, "id-B", int64(len(data)), claim); !errors.Is(err, ErrPrefixChanged) {
		t.Fatalf("Check with other identity: err = %v, want ErrPrefixChanged", err)
	}
	if _, _, err := store.DigestAt(ctx, proofKey, path, "id-B", int64(len(data))); !errors.Is(err, ErrPrefixChanged) {
		t.Fatalf("DigestAt with other identity: err = %v, want ErrPrefixChanged", err)
	}
	p, err := store.Load(proofKey)
	if err != nil {
		t.Fatal(err)
	}
	if p.Tainted {
		t.Fatalf("identity refusal tainted the proof: %s", p.TaintReason)
	}
	if err := store.Check(ctx, proofKey, path, "id-A", int64(len(data)), claim); err != nil {
		t.Fatalf("same identity after a refusal: %v", err)
	}

	now := time.Date(2026, 11, 6, 9, 30, 0, 0, time.UTC)
	if _, err := store.AuditStep(ctx, proofKey, path, "id-B", now, time.Hour, proofMiB); !errors.Is(err, ErrPrefixChanged) {
		t.Fatalf("AuditStep with other identity: err = %v, want ErrPrefixChanged", err)
	}
	p, err = store.Load(proofKey)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Tainted || p.TaintReason != "audit-identity" {
		t.Fatalf("audit identity mismatch: tainted=%v reason=%q, want audit-identity", p.Tainted, p.TaintReason)
	}
}

// TestProofCorruptVersionAndKeyMismatchFailClosed checks that a damaged, unknown-version
// or foreign-key record fails loudly. Check and DigestAt must not start a fresh proof in
// its place. Reset is the only call that replaces the record.
func TestProofCorruptVersionAndKeyMismatchFailClosed(t *testing.T) {
	ctx := context.Background()
	data := proofBytes(4096, 0x44)
	path := proofNativeFile(t, data)
	store := proofStoreAt(t)
	claim := proofSHA(data[:10])

	// A missing record is an empty proof, not an error.
	empty, err := store.Load("never-written")
	if err != nil {
		t.Fatalf("missing record: %v", err)
	}
	if empty.Key != "never-written" || len(empty.Ladder) != 0 {
		t.Fatalf("missing record should be empty: %+v", empty)
	}

	if err := store.Reset(proofKey, "id-A"); err != nil {
		t.Fatal(err)
	}
	valid, err := os.ReadFile(store.path(proofKey))
	if err != nil {
		t.Fatal(err)
	}

	// Key mismatch: a valid record for key 1 copied under key 2's file name.
	const other = "native:key-2"
	if err := os.WriteFile(store.path(other), valid, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(other); !errors.Is(err, ErrProofCorrupt) {
		t.Fatalf("key mismatch Load: err = %v, want ErrProofCorrupt", err)
	}
	if err := store.Check(ctx, other, path, "id-A", 10, claim); !errors.Is(err, ErrProofCorrupt) {
		t.Fatalf("key mismatch Check: err = %v, want ErrProofCorrupt", err)
	}
	if err := store.Reset(other, "id-A"); err != nil {
		t.Fatal(err)
	}
	if p, err := store.Load(other); err != nil || p.Key != other {
		t.Fatalf("after Reset: key=%q err=%v", p.Key, err)
	}

	// Damaged JSON.
	if err := os.WriteFile(store.path(proofKey), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(proofKey); !errors.Is(err, ErrProofCorrupt) {
		t.Fatalf("corrupt Load: err = %v, want ErrProofCorrupt", err)
	}
	if _, _, err := store.DigestAt(ctx, proofKey, path, "id-A", 10); !errors.Is(err, ErrProofCorrupt) {
		t.Fatalf("corrupt DigestAt: err = %v, want ErrProofCorrupt", err)
	}
	if err := store.Reset(proofKey, "id-A"); err != nil {
		t.Fatal(err)
	}
	if err := store.Check(ctx, proofKey, path, "id-A", 10, claim); err != nil {
		t.Fatalf("after Reset: %v", err)
	}

	// Unknown format version.
	if err := os.WriteFile(store.path(proofKey), []byte(`{"version":2,"key":"native:key-1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(proofKey); !errors.Is(err, ErrProofVersion) {
		t.Fatalf("version Load: err = %v, want ErrProofVersion", err)
	}
	if err := store.Check(ctx, proofKey, path, "id-A", 10, claim); !errors.Is(err, ErrProofVersion) {
		t.Fatalf("version Check: err = %v, want ErrProofVersion", err)
	}
	if err := store.Reset(proofKey, "id-A"); err != nil {
		t.Fatal(err)
	}
	if err := store.Check(ctx, proofKey, path, "id-A", 10, claim); err != nil {
		t.Fatalf("after Reset: %v", err)
	}
}
