package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"agentrepo/internal/model"
	"agentrepo/internal/repository/hubdb"
	"agentrepo/internal/service/sessions"
)

// DatabasePath is the SQLite file under a data directory. WAL and SHM files
// are created beside it by SQLite.
func DatabasePath(dataDir string) string {
	return filepath.Join(dataDir, "hub", "agentrepo.db")
}

// Service is the in-process Hub. With a catalog it is local mode: scans stay
// on the native homes and the directory snapshot plus attributes are stored in
// SQLite. Without a catalog it is hub mode and only reads what was persisted.
type Service struct {
	store    *hubdb.Store
	catalog  *sessions.Catalog
	deviceID string
	legacy   string

	mu            sync.Mutex
	legacyChecked bool
	legacyProblem error
	// beforePersist is invoked with the scanned sessions while mu is held,
	// before ReplaceDirectory. Nil in production.
	beforePersist func([]model.Session)
}

// SetBeforePersist installs a hook that runs after a native scan and before
// the directory snapshot is written. The service lock is held across the
// call, so fn must not call back into Service. A nil hook clears it.
func (s *Service) SetBeforePersist(fn func([]model.Session)) {
	s.mu.Lock()
	s.beforePersist = fn
	s.mu.Unlock()
}

// OpenLocal opens the database and attaches a read-only native catalog.
// metadata.json is imported by the first list, problem check, or attribute
// write. Open itself does not read that file.
func OpenLocal(dataDir string, roots []sessions.Root) (*Service, error) {
	return open(dataDir, sessions.New(roots))
}

// OpenHub opens the database without a native scanner. Directory rows are the
// ones local mode last persisted.
func OpenHub(dataDir string) (*Service, error) {
	return open(dataDir, nil)
}

func open(dataDir string, catalog *sessions.Catalog) (*Service, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("无法创建数据目录：%w", err)
	}
	st, err := hubdb.Open(DatabasePath(dataDir))
	if err != nil {
		return nil, err
	}
	return &Service{
		store:    st,
		catalog:  catalog,
		deviceID: st.DeviceID(),
		legacy:   filepath.Join(dataDir, "metadata.json"),
	}, nil
}

// Close releases the database file. On Windows this must happen before the
// data directory is removed.
func (s *Service) Close() error {
	if s == nil || s.store == nil {
		return nil
	}
	return s.store.Close()
}

// Problem re-reads a damaged metadata.json so a repair is visible, and imports
// a healthy file that has not been imported yet. A nil error means attributes
// are writable.
func (s *Service) Problem() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.reconcileLocked(false)
	var lf *legacyFileError
	if errors.As(err, &lf) {
		return lf.err
	}
	return err
}

// List returns sessions with attributes applied. The second result is the
// metadata warning for the UI banner.
func (s *Service) List() ([]sessions.Session, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	meta, err := s.legacyWarningLocked()
	if err != nil {
		return nil, "", err
	}
	anns, err := s.store.Annotations(context.Background())
	if err != nil {
		return nil, "", err
	}
	items, err := s.sessionsLocked()
	if err != nil {
		return nil, "", err
	}
	out := make([]sessions.Session, len(items))
	for i, item := range items {
		out[i] = ApplyAnnotation(item, anns[item.Key])
	}
	return out, meta, nil
}

// Refresh rescans native homes in local mode and replaces the persisted
// directory snapshot. Hub mode has nothing to scan.
func (s *Service) Refresh() ([]string, []model.WarningDetail, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.catalog == nil {
		return []string{}, []model.WarningDetail{}, nil
	}
	_, warnings := s.catalog.Refresh()
	if warnings == nil {
		warnings = []string{}
	}
	details := s.catalog.WarningDetails()
	if details == nil {
		details = []model.WarningDetail{}
	}
	scanned := s.catalog.List()
	if s.beforePersist != nil {
		s.beforePersist(scanned)
	}
	if err := s.store.ReplaceDirectory(context.Background(), s.deviceID, scanned, s.catalog.Roots); err != nil {
		return nil, nil, err
	}
	return warnings, details, nil
}

// Get returns the native session. Attributes are applied by Apply, so history
// and terminal launch keep using the file path from the scan.
func (s *Service) Get(key string) (sessions.Session, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.catalog != nil {
		item, ok := s.catalog.Get(key)
		return item, ok, nil
	}
	return s.store.Session(context.Background(), s.deviceID, key)
}

// Roots returns configured native homes. Hub mode returns the roots last
// stored by a local refresh.
func (s *Service) Roots() []sessions.Root {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.catalog != nil {
		out := make([]sessions.Root, len(s.catalog.Roots))
		copy(out, s.catalog.Roots)
		return out
	}
	roots, err := s.store.Roots(context.Background(), s.deviceID)
	if err != nil {
		return nil
	}
	return roots
}

// Annotation returns the stored override. A corrupt legacy file does not
// fail the read; SetAnnotation is what refuses the write.
func (s *Service) Annotation(key string) (sessions.Annotation, error) {
	return s.store.Annotation(context.Background(), key)
}

// SetAnnotation persists one override in SQLite. metadata.json is never
// rewritten. A damaged legacy file refuses the write so it cannot be silently
// replaced, matching M1.0.
func (s *Service) SetAnnotation(key string, a sessions.Annotation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.reconcileLocked(true); err != nil {
		var lf *legacyFileError
		if errors.As(err, &lf) {
			return fmt.Errorf("%w，已停止保存以避免覆盖：%s。请修复或移走该文件后重试。",
				sessions.ErrMetadataCorrupt, s.legacy)
		}
		return err
	}
	return s.store.SetAnnotation(context.Background(), key, a)
}

// Apply overlays the stored override onto s.
func (s *Service) Apply(item sessions.Session) (sessions.Session, error) {
	a, err := s.store.Annotation(context.Background(), item.Key)
	if err != nil {
		return sessions.Session{}, err
	}
	return ApplyAnnotation(item, a), nil
}

func (s *Service) sessionsLocked() ([]sessions.Session, error) {
	if s.catalog != nil {
		return s.catalog.List(), nil
	}
	return s.store.ListSessions(context.Background(), s.deviceID)
}

func (s *Service) legacyWarningLocked() (string, error) {
	err := s.reconcileLocked(false)
	var lf *legacyFileError
	if errors.As(err, &lf) {
		return lf.Error(), nil
	}
	return "", err
}

// reconcileLocked reads metadata.json without writing it. force is true before
// an attribute write so a file that broke after startup is still refused.
func (s *Service) reconcileLocked(force bool) error {
	if !force && s.legacyChecked && s.legacyProblem == nil {
		return nil
	}
	raw, err := os.ReadFile(s.legacy)
	if errors.Is(err, os.ErrNotExist) {
		s.legacyChecked = true
		s.legacyProblem = nil
		return nil
	}
	if err != nil {
		s.legacyChecked = true
		s.legacyProblem = &legacyFileError{err: fmt.Errorf("无法读取管理属性文件 %s：%v", s.legacy, err)}
		return s.legacyProblem
	}
	var data map[string]sessions.Annotation
	if err := json.Unmarshal(raw, &data); err != nil {
		s.legacyChecked = true
		s.legacyProblem = &legacyFileError{err: fmt.Errorf("%w：%s（%v）", sessions.ErrMetadataCorrupt, s.legacy, err)}
		return s.legacyProblem
	}
	sum := sha256.Sum256(raw)
	if err := s.store.ImportAnnotations(context.Background(), s.legacy, hex.EncodeToString(sum[:]), data); err != nil {
		return err
	}
	s.legacyChecked = true
	s.legacyProblem = nil
	return nil
}

var _ Directory = (*Service)(nil)

// legacyFileError marks a metadata.json problem. SQLite failures are not wrapped
// in it, so the caller can still surface them as storage errors.
type legacyFileError struct{ err error }

func (e *legacyFileError) Error() string { return e.err.Error() }
func (e *legacyFileError) Unwrap() error { return e.err }
