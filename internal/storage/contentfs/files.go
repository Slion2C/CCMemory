package contentfs

import (
	"io/fs"
	"os"
	"path/filepath"

	"agentrepo/internal/content"
	"agentrepo/internal/platform/atomicfile"
)

type Store struct{ dir string }

func New(dir string) *Store                             { return &Store{dir: dir} }
func ObjectsDir(dir string) string                      { return filepath.Join(dir, "hub", "objects") }
func UploadsDir(dir string) string                      { return filepath.Join(dir, "hub", "uploads") }
func (s *Store) ObjectsDir() string                     { return ObjectsDir(s.dir) }
func (s *Store) UploadsDir() string                     { return UploadsDir(s.dir) }
func (*Store) Stat(p string) (fs.FileInfo, error)       { return os.Stat(p) }
func (*Store) Open(p string) (*os.File, error)          { return os.Open(p) }
func (*Store) CreateTemp(p, n string) (*os.File, error) { return os.CreateTemp(p, n) }
func (*Store) MkdirAll(p string, m fs.FileMode) error   { return os.MkdirAll(p, m) }
func (*Store) Remove(p string) error                    { return os.Remove(p) }
func (*Store) RemoveAll(p string) error                 { return os.RemoveAll(p) }
func (*Store) ReadDir(p string) ([]fs.DirEntry, error)  { return os.ReadDir(p) }
func (*Store) Replace(a, b string) error                { return atomicfile.Replace(a, b) }

var _ content.Files = (*Store)(nil)
