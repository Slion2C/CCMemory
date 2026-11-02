package content

import (
	"io/fs"
	"os"
)

// Files supplies the physical CAS operations. Publication precedes the database commit.
type Files interface {
	ObjectsDir() string
	UploadsDir() string
	Stat(string) (fs.FileInfo, error)
	Open(string) (*os.File, error)
	CreateTemp(string, string) (*os.File, error)
	MkdirAll(string, fs.FileMode) error
	Remove(string) error
	RemoveAll(string) error
	ReadDir(string) ([]fs.DirEntry, error)
	Replace(string, string) error
}
