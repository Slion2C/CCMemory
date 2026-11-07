package livesync

import (
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"slices"
)

// ErrPrefixInvalid means a prefix cut offset is negative.
var ErrPrefixInvalid = errors.New("前缀偏移量无效")

// ErrPrefixSourceChanged means the source file changed, or its path stopped
// naming the opened file, while prefix digests were being computed.
var ErrPrefixSourceChanged = errors.New("原生文件在校验期间发生变化")

const (
	// multiPrefixChunk is the largest single read MultiPrefixDigest issues.
	multiPrefixChunk = 1 << 20
	// multiPrefixMaxCut is the largest cut MultiPrefixDigest accepts (8 GiB).
	multiPrefixMaxCut int64 = 8 << 30
)

// PrefixProof is the SHA-256 of bytes [0, cut) of one source. SHA256 is the
// lowercase hex digest. Hasher is the binary SHA-256 state at cut, in the same
// format as Ledger.Hasher, so a caller can resume hashing from cut.
type PrefixProof struct {
	SHA256 string
	Hasher []byte
}

// MultiPrefixDigest hashes src in one sequential pass from offset 0 to the
// largest cut and returns a PrefixProof for each distinct cut. cuts may be
// unsorted and may repeat; zero is a valid cut. Each source byte is read at
// most once, in reads of at most 1 MiB. ctx is checked before every read.
//
// Errors are returned with a nil map, never a partial map. A negative cut
// returns ErrPrefixInvalid. A cut above 8 GiB returns ErrPrefixTooLarge. A
// source shorter than a cut returns ErrPrefixShort. All cuts are validated
// before the first read.
//
// The digests describe the bytes this call actually read. They do not
// snapshot a file that another process may change. The caller must keep the
// source stable or detect changes.
func MultiPrefixDigest(ctx context.Context, src io.ReaderAt, cuts []int64) (map[int64]PrefixProof, error) {
	for _, cut := range cuts {
		if err := checkPrefixCut(cut); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sorted := slices.Clone(cuts)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	out := make(map[int64]PrefixProof, len(sorted))
	if len(sorted) == 0 {
		return out, nil
	}
	buf := make([]byte, min(sorted[len(sorted)-1], multiPrefixChunk))
	h := sha256.New()
	var off int64
	for _, cut := range sorted {
		for off < cut {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			want := min(cut-off, int64(len(buf)))
			n, err := src.ReadAt(buf[:want], off)
			if n < 0 || int64(n) > want {
				return nil, fmt.Errorf("原生文件读取返回了无效字节数 %d", n)
			}
			if err != nil && !errors.Is(err, io.EOF) {
				return nil, err
			}
			if n == 0 && err == nil {
				return nil, io.ErrNoProgress
			}
			if int64(n) < want && errors.Is(err, io.EOF) {
				return nil, ErrPrefixShort
			}
			h.Write(buf[:n])
			off += int64(n)
		}
		proof, err := snapshotPrefix(h)
		if err != nil {
			return nil, err
		}
		out[cut] = proof
	}
	return out, nil
}

// checkPrefixCut rejects cuts that MultiPrefixDigest cannot serve.
func checkPrefixCut(cut int64) error {
	switch {
	case cut < 0:
		return fmt.Errorf("%w：偏移量 %d 为负", ErrPrefixInvalid, cut)
	case cut > multiPrefixMaxCut:
		return fmt.Errorf("%w：偏移量 %d 超过 %d 字节", ErrPrefixTooLarge, cut, multiPrefixMaxCut)
	}
	return nil
}

// snapshotPrefix copies the digest and the binary state of h without changing h.
func snapshotPrefix(h hash.Hash) (PrefixProof, error) {
	m, ok := h.(encoding.BinaryMarshaler)
	if !ok {
		return PrefixProof{}, errors.New("sha256 状态不可序列化")
	}
	state, err := m.MarshalBinary()
	if err != nil {
		return PrefixProof{}, err
	}
	return PrefixProof{SHA256: hex.EncodeToString(h.Sum(nil)), Hasher: state}, nil
}

// PrefixDigestsForFile returns a PrefixProof for each cut of the file at path,
// computed in one streaming pass over the opened file. Every cut must lie in
// [0, maxBytes]. A cut above maxBytes returns ErrPrefixTooLarge before the file
// is opened.
//
// The path is checked against the open handle before and after the read. If
// the path no longer names that file, or its size or modification time moved
// during the call, the call returns ErrPrefixSourceChanged. These metadata
// checks only detect a change. Every digest comes from the bytes actually read,
// and metadata never replaces a read. On any error the map is nil, and the
// function writes nothing to disk.
func PrefixDigestsForFile(ctx context.Context, path string, cuts []int64, maxBytes int64) (map[int64]PrefixProof, error) {
	for _, cut := range cuts {
		if err := checkPrefixCut(cut); err != nil {
			return nil, err
		}
		if cut > maxBytes {
			return nil, ErrPrefixTooLarge
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if err := verifySourceUnchanged(path, file, before); err != nil {
		return nil, err
	}
	proofs, err := MultiPrefixDigest(ctx, file, cuts)
	if err != nil {
		return nil, err
	}
	if err := verifySourceUnchanged(path, file, before); err != nil {
		return nil, err
	}
	return proofs, nil
}

// verifySourceUnchanged fails with ErrPrefixSourceChanged when path does not
// name the open file, or when the handle's size or modification time differs
// from want. It only detects changes; it never decides a digest.
func verifySourceUnchanged(path string, file *os.File, want os.FileInfo) error {
	now, err := file.Stat()
	if err != nil {
		return err
	}
	named, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return ErrPrefixSourceChanged
	}
	if err != nil {
		return err
	}
	if !os.SameFile(now, named) || now.Size() != want.Size() || !now.ModTime().Equal(want.ModTime()) {
		return ErrPrefixSourceChanged
	}
	return nil
}
