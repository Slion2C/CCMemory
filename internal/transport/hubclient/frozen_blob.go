package hubclient

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Frozen-file proofs let the init step skip its whole-file hash when the caller
// has already hashed the same file.
//
// Caller contract. A proof is valid only for a private, immutable frozen object:
// a file that nothing can change from PrepareFrozenBlob until the upload is done.
// The stepped protocol already requires this immutability for its parts. Do not
// make a proof for a live or mutable file, including a file under the native
// prefix. File metadata is not a proof. The proof is a completed hash of the
// exact bytes, and each init re-checks the file's identity, size and mtime. A
// change that keeps all three is not seen at init. The Hub still hashes the
// merged object at completion and refuses a wrong object there.
//
// A proof has no exported fields and no JSON form, so a caller cannot forge one.
// The zero value is invalid. A proof that does not match the request is an error
// before any request is sent. The upload never falls back to a full hash.

// ErrBlobProofInvalid means a frozen-file proof cannot be used for this request.
// The proof is zero or forged, it names another path, digest or size, or the
// file no longer has the identity, size or mtime that the proof recorded. A
// symlink or other non-regular leaf is refused too. No request is sent.
var ErrBlobProofInvalid = errors.New("冻结文件证明无效、与请求不一致，或文件已变化")

// FrozenBlobProof records one whole-file hash of a private, immutable file. Make
// it with PrepareFrozenBlob and set it on BlobClient.PreparedFile.
type FrozenBlobProof struct {
	path   string
	digest string
	size   int64
	info   fs.FileInfo
}

// PrepareFrozenBlob hashes the regular file at path once, outside any upload. It
// reads in 1 MiB steps and checks ctx between steps. A symlink or other
// non-regular leaf is refused before the file is read. Files over the Hub's
// 8 GiB limit are refused. It sends no request and writes no file.
//
// The file must match expectedDigest and size. Its identity, size and mtime are
// checked before and after the read, so a file that changes during the hash is
// refused.
func PrepareFrozenBlob(ctx context.Context, path, expectedDigest string, size int64) (*FrozenBlobProof, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	digest := normalizeDigest(expectedDigest)
	if !validDigest(digest) {
		return nil, fmt.Errorf("%w：无效的内容哈希", ErrBlobProofInvalid)
	}
	if size < 0 || size > blobHubMaxObjectBytes {
		return nil, fmt.Errorf("%w：对象大小超出上限", ErrBlobProofInvalid)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("%w：%w", ErrBlobProofInvalid, err)
	}
	leaf, err := lstatFrozenLeaf(abs)
	if err != nil {
		return nil, err
	}
	if leaf.Size() != size {
		return nil, fmt.Errorf("%w：本地大小 %d，期望 %d", ErrBlobFileMismatch, leaf.Size(), size)
	}
	file, err := os.Open(abs)
	if err != nil {
		return nil, fmt.Errorf("%w：%w", ErrBlobProofInvalid, err)
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("%w：%w", ErrBlobProofInvalid, err)
	}
	if !sameFrozenState(leaf, before) {
		return nil, fmt.Errorf("%w：文件在打开时已变化", ErrBlobProofInvalid)
	}
	got, n, err := hashBlobFileContext(ctx, file)
	if err != nil {
		return nil, err
	}
	if n != size || got != digest {
		return nil, fmt.Errorf("%w：期望 %s（%d 字节），实际 %s（%d 字节）", ErrBlobFileMismatch, digest, size, got, n)
	}
	after, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("%w：%w", ErrBlobProofInvalid, err)
	}
	leafAfter, err := lstatFrozenLeaf(abs)
	if err != nil {
		return nil, err
	}
	if !sameFrozenState(before, after) || !sameFrozenState(before, leafAfter) {
		return nil, fmt.Errorf("%w：文件在校验期间变化", ErrBlobProofInvalid)
	}
	return &FrozenBlobProof{path: abs, digest: digest, size: size, info: after}, nil
}

// checkInitFile is the init step's file check. Without a proof it hashes the
// whole file, as before. With a proof it checks the seal and skips the hash. A
// proof that does not match is an error, and the check never falls back to hashing.
func (c *BlobClient) checkInitFile(ctx context.Context, path, digest string, size int64) error {
	if c.PreparedFile == nil {
		return verifyBlobFileForInit(ctx, path, digest, size)
	}
	return c.PreparedFile.sealFor(path, digest, size)
}

// sealFor checks a proof against one init request. It reads no file data. It
// compares the path, digest and size. Then it checks the leaf's identity, size
// and mtime, and it opens the file once to confirm that the handle is the same
// file.
func (p *FrozenBlobProof) sealFor(path, digest string, size int64) error {
	if p == nil || p.info == nil || p.path == "" {
		return fmt.Errorf("%w：证明为空或不是由 PrepareFrozenBlob 生成", ErrBlobProofInvalid)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("%w：%w", ErrBlobProofInvalid, err)
	}
	if abs != p.path || digest != p.digest || size != p.size {
		return fmt.Errorf("%w：路径、哈希或大小与证明不一致", ErrBlobProofInvalid)
	}
	leaf, err := lstatFrozenLeaf(abs)
	if err != nil {
		return err
	}
	if !sameFrozenState(p.info, leaf) {
		return fmt.Errorf("%w：文件的身份、大小或修改时间已变化", ErrBlobProofInvalid)
	}
	file, err := os.Open(abs)
	if err != nil {
		return fmt.Errorf("%w：%w", ErrBlobProofInvalid, err)
	}
	defer file.Close()
	handle, err := file.Stat()
	if err != nil {
		return fmt.Errorf("%w：%w", ErrBlobProofInvalid, err)
	}
	if !sameFrozenState(p.info, handle) {
		return fmt.Errorf("%w：文件在检查期间变化", ErrBlobProofInvalid)
	}
	return nil
}

// lstatFrozenLeaf reads the leaf's own metadata without following a symlink.
// Anything that is not a regular file, including a symlink or junction, is refused.
func lstatFrozenLeaf(path string) (fs.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("%w：%w", ErrBlobProofInvalid, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w：%s 不是普通文件", ErrBlobProofInvalid, path)
	}
	return info, nil
}

// sameFrozenState reports whether two views of one file agree on identity, size
// and mtime, and both describe a regular file.
func sameFrozenState(a, b fs.FileInfo) bool {
	return a.Mode().IsRegular() && b.Mode().IsRegular() &&
		os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}
