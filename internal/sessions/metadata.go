package sessions

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

// Annotation is the user-managed state of one session. It is stored beside the
// data directory and never written back to native Agent records.
type Annotation struct {
	Title    string `json:"title"`
	Favorite bool   `json:"favorite"`
	Hidden   bool   `json:"hidden"`
}

// ErrMetadataCorrupt reports that metadata.json cannot be parsed. Writes stay
// refused until the user repairs or removes the file; the file itself is never
// reset or overwritten, because that would destroy the only copy of the data.
var ErrMetadataCorrupt = errors.New("管理属性文件已损坏")

// Metadata is the durable map of session key to Annotation. All access is
// serialized; writes replace the whole file atomically.
type Metadata struct {
	mu   sync.Mutex
	path string
	data map[string]Annotation
	// problem is non-nil while the on-disk file exists but cannot be read or
	// parsed. It is re-checked on demand so repairing the file takes effect
	// without restarting the service.
	problem error
}

// OpenMetadata loads (or creates) the metadata store in dir. A corrupt file is
// not an error: the returned store is healthy enough to serve the read-only
// catalog, reports the problem via Problem and refuses writes via Set.
func OpenMetadata(dir string) (*Metadata, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	m := &Metadata{
		path: filepath.Join(dir, "metadata.json"),
		data: map[string]Annotation{},
	}
	m.loadLocked()
	return m, nil
}

// loadLocked reads the current file. A missing file is an empty store; any
// other failure is recorded as problem instead of returned, so the server can
// still start.
func (m *Metadata) loadLocked() {
	raw, err := os.ReadFile(m.path)
	if errors.Is(err, os.ErrNotExist) {
		m.data = map[string]Annotation{}
		m.problem = nil
		return
	}
	if err != nil {
		m.problem = fmt.Errorf("无法读取管理属性文件 %s：%v", m.path, err)
		return
	}
	var data map[string]Annotation
	if err := json.Unmarshal(raw, &data); err != nil {
		m.problem = fmt.Errorf("%w：%s（%v）", ErrMetadataCorrupt, m.path, err)
		return
	}
	if data == nil {
		data = map[string]Annotation{}
	}
	m.data = data
	m.problem = nil
}

// Problem returns the current corruption/unreadability error, or nil when the
// store is usable. It re-reads the file first, so a repaired file clears the
// warning without a restart.
func (m *Metadata) Problem() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.problem != nil {
		m.loadLocked()
	}
	return m.problem
}

// Get returns the stored annotation for one session key.
func (m *Metadata) Get(key string) Annotation {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.data[key]
}

// Apply returns a copy of s with the stored display name, favorite and hidden
// flags overlaid. A blank stored title never overrides the native title.
func (m *Metadata) Apply(s Session) Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	return applyLocked(s, m.data[s.Key])
}

// ApplyAll overlays the store onto a list of catalog sessions in one lock.
func (m *Metadata) ApplyAll(items []Session) []Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Session, len(items))
	for i, item := range items {
		out[i] = applyLocked(item, m.data[item.Key])
	}
	return out
}

func applyLocked(s Session, a Annotation) Session {
	if a.Title != "" {
		s.Title = a.Title
	}
	s.Favorite = a.Favorite
	s.Hidden = a.Hidden
	return s
}

// Set stores one annotation. An empty annotation removes the entry, which is
// how clearing a custom title returns the session to its native title. While
// the file is corrupt, Set first tries to reload it and refuses to write if it
// is still damaged.
func (m *Metadata) Set(key string, a Annotation) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Always re-read before writing: if the file was damaged or edited while
	// the server was running, adopt the on-disk state (or refuse to write)
	// instead of overwriting it blindly.
	m.loadLocked()
	if m.problem != nil {
		return fmt.Errorf("%w，已停止保存以避免覆盖：%s。请修复或移走该文件后重试。",
			ErrMetadataCorrupt, m.path)
	}

	next := make(map[string]Annotation, len(m.data)+1)
	for k, v := range m.data {
		next[k] = v
	}
	if a == (Annotation{}) {
		delete(next, key)
	} else {
		next[key] = a
	}

	raw, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if err := writeFileAtomic(m.path, raw); err != nil {
		return fmt.Errorf("无法保存管理属性：%w", err)
	}
	m.data = next
	return nil
}

// writeFileAtomic writes data to a temporary file in the destination directory,
// flushes it to disk, then renames it over the destination. The rename retries
// briefly on Windows, where a reader (indexer, antivirus, editor) can hold the
// destination open for a few milliseconds and make it fail with a sharing
// violation.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "metadata-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)

	if err = f.Chmod(0o600); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}

	attempts := 1
	if runtime.GOOS == "windows" {
		attempts = 20
	}
	for i := 0; i < attempts; i++ {
		err = os.Rename(tmp, path)
		if err == nil {
			return nil
		}
		if i+1 < attempts {
			time.Sleep(time.Duration(10*(i+1)) * time.Millisecond)
		}
	}
	return err
}
