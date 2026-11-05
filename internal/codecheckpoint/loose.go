package codecheckpoint

import (
	"compress/zlib"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// blobDigest is what one pass over a file yields: the git blob id, and the SHA-256 that the
// manifest records.
type blobDigest struct {
	blob   string
	sha256 string
	size   int64
}

// storeBlob streams src into a loose git object under objectsDir and returns its digests.
// The object is hashed from the same bytes that are written, so the blob id always matches
// the content. Reading stops at size+1 bytes, so growth shows up as ErrSourceChanged.
func storeBlob(objectsDir string, src io.Reader, size int64, store bool) (blobDigest, error) {
	sha1h := sha1.New()
	sha256h := sha256.New()
	header := fmt.Sprintf("blob %d\x00", size)
	sha1h.Write([]byte(header))

	var tmp *os.File
	var zw io.WriteCloser
	writers := []io.Writer{sha1h, sha256h}
	if store {
		if err := os.MkdirAll(objectsDir, 0o755); err != nil {
			return blobDigest{}, err
		}
		f, err := os.CreateTemp(objectsDir, "tmp_obj_")
		if err != nil {
			return blobDigest{}, err
		}
		tmp = f
		zw = zlib.NewWriter(f)
		if _, err := zw.Write([]byte(header)); err != nil {
			cleanupTemp(tmp)
			return blobDigest{}, err
		}
		writers = append(writers, zw)
	}
	n, err := io.Copy(io.MultiWriter(writers...), io.LimitReader(src, size+1))
	if err != nil {
		cleanupTemp(tmp)
		return blobDigest{}, err
	}
	if n != size {
		cleanupTemp(tmp)
		return blobDigest{}, fmt.Errorf("%w: file read %d bytes, expected %d", ErrSourceChanged, n, size)
	}
	d := blobDigest{
		blob:   hex.EncodeToString(sha1h.Sum(nil)),
		sha256: hex.EncodeToString(sha256h.Sum(nil)),
		size:   size,
	}
	if !store {
		return d, nil
	}
	if err := zw.Close(); err != nil {
		cleanupTemp(tmp)
		return blobDigest{}, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return blobDigest{}, err
	}
	if err := placeObject(objectsDir, d.blob, tmp.Name()); err != nil {
		return blobDigest{}, err
	}
	return d, nil
}

// placeObject moves a finished temp file to objects/<xx>/<rest>. An existing object is left
// alone, because identical content gives an identical id.
func placeObject(objectsDir, id, tmpPath string) error {
	dir := filepath.Join(objectsDir, id[:2])
	if err := os.MkdirAll(dir, 0o755); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	final := filepath.Join(dir, id[2:])
	if _, err := os.Lstat(final); err == nil {
		return os.Remove(tmpPath)
	}
	return os.Rename(tmpPath, final)
}

func cleanupTemp(f *os.File) {
	if f == nil {
		return
	}
	_ = f.Close()
	_ = os.Remove(f.Name())
}

// sumFile hashes the file's bytes with SHA-256 and checks that its size equals size.
func sumFile(src io.Reader, size int64) (string, error) {
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(src, size+1))
	if err != nil {
		return "", err
	}
	if n != size {
		return "", fmt.Errorf("%w: file read %d bytes, expected %d", ErrSourceChanged, n, size)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
