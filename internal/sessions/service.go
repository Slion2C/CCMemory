package sessions

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"

	"agentrepo/internal/auth"
)

// Service coordinates a session directory, history, attributes and legacy import.
// Sources are injected; it neither opens storage nor chooses a process mode.
type Service struct {
	store        Store
	source       Source
	content      HistoryReader
	deviceID     string
	legacy       LegacyAnnotations
	repositories RepositorySupport

	mu            sync.Mutex
	legacyChecked bool
	legacyProblem error
	// beforePersist is invoked with the scanned sessions while mu is held,
	// before ReplaceDirectory. Nil in production.
	beforePersist func([]Session)
}

// SetBeforePersist installs a hook that runs after a native scan and before
// the directory snapshot is written. The service lock is held across the
// call, so fn must not call back into Service. A nil hook clears it.
func (s *Service) SetBeforePersist(fn func([]Session)) {
	s.mu.Lock()
	s.beforePersist = fn
	s.mu.Unlock()
}

// SessionsFor lists the directory and drops sessions outside repos.
func (s *Service) SessionsFor(repos []string) ([]Session, string, error) {
	items, warning, err := s.List()
	if err != nil {
		return nil, "", err
	}
	return FilterSessions(items, repos), warning, nil
}

// Authorize applies the repository boundary to one session key.
func (s *Service) Authorize(repos []string, key string) (Session, bool, error) {
	items, _, err := s.List()
	if err != nil {
		return Session{}, false, err
	}
	for _, item := range items {
		if item.Key != key {
			continue
		}
		// Decide against this exact snapshot and return the same row that was
		// checked. A concurrent re-pair or refresh cannot authorize one row and
		// then return a different version from a second read.
		return Decide(repos, item, true, nil, items)
	}
	if auth.FullAccess(repos) {
		return Session{}, false, nil
	}
	return Decide(repos, Session{}, false, nil, items)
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
func (s *Service) List() ([]Session, string, error) {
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
	items, err := s.source.List(context.Background())
	if err != nil {
		return nil, "", err
	}
	out := make([]Session, len(items))
	for i, item := range items {
		out[i] = ApplyAnnotation(item, anns[item.Key])
	}
	return out, meta, nil
}

// Refresh asks the source for a new directory and persists it. A source with
// nothing to scan (hub mode) leaves the stored snapshot untouched.
func (s *Service) Refresh() ([]string, []WarningDetail, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap, err := s.source.Refresh(context.Background())
	if err != nil {
		return nil, nil, err
	}
	if snap.Scanned {
		if s.beforePersist != nil {
			s.beforePersist(snap.Sessions)
		}
		items := snap.Sessions
		var workspaces []RepoWorkspace
		if s.repositories.Enrich != nil {
			items, workspaces = s.repositories.Enrich(context.Background(), s.deviceID, items)
		}
		if err := s.store.ReplaceDirectory(context.Background(), s.deviceID, items, snap.Roots, workspaces); err != nil {
			return nil, nil, err
		}
	}
	if s.repositories.Refreshed != nil {
		s.repositories.Refreshed()
	}
	if snap.Warnings == nil {
		snap.Warnings = []string{}
	}
	if snap.Details == nil {
		snap.Details = []WarningDetail{}
	}
	return snap.Warnings, snap.Details, nil
}

// Get returns the native session. Attributes are applied by Apply, so history
// and terminal launch keep using the file path from the scan.
func (s *Service) Get(key string) (Session, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.source.Get(context.Background(), key)
}

// Roots returns configured native homes. Hub mode returns the roots last
// stored by a local refresh.
func (s *Service) Roots() []Root {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.source.Roots(context.Background())
}

// History returns one page of a session transcript. The second result reports
// whether the session is in the directory; the service does not hold the lock
// while reading, so a large page never delays a refresh.
func (s *Service) History(key string, before int64) (History, bool, error) {
	s.mu.Lock()
	item, ok, err := s.source.Get(context.Background(), key)
	s.mu.Unlock()
	if err != nil || !ok {
		return History{}, ok, err
	}
	if !s.IsLocalSession(item) {
		return History{}, true, errors.New("远程设备的会话历史尚不支持读取")
	}
	history, err := s.content.History(context.Background(), item, before)
	return history, true, err
}

// Annotation returns the stored override. A corrupt legacy file does not
// fail the read; SetAnnotation is what refuses the write.
func (s *Service) Annotation(key string) (Annotation, error) {
	return s.store.Annotation(context.Background(), key)
}

// SetAnnotation persists one override in SQLite. metadata.json is never
// rewritten. A damaged legacy file refuses the write so it cannot be silently
// replaced, matching M1.0.
func (s *Service) SetAnnotation(key string, a Annotation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.reconcileLocked(true); err != nil {
		var lf *legacyFileError
		if errors.As(err, &lf) {
			return fmt.Errorf("%w，已停止保存以避免覆盖：%s。请修复或移走该文件后重试。",
				ErrMetadataCorrupt, s.legacy.Path())
		}
		return err
	}
	return s.store.SetAnnotation(context.Background(), key, a)
}

// Apply overlays the stored override onto s.
func (s *Service) Apply(item Session) (Session, error) {
	a, err := s.store.Annotation(context.Background(), item.Key)
	if err != nil {
		return Session{}, err
	}
	return ApplyAnnotation(item, a), nil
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
	data, checksum, err := s.legacy.Read()
	if errors.Is(err, os.ErrNotExist) {
		s.legacyChecked = true
		s.legacyProblem = nil
		return nil
	}
	if err != nil {
		s.legacyChecked = true
		s.legacyProblem = &legacyFileError{err: err}
		return s.legacyProblem
	}
	if err := s.store.ImportAnnotations(context.Background(), s.legacy.Path(), checksum, data); err != nil {
		return err
	}
	s.legacyChecked = true
	s.legacyProblem = nil
	return nil
}

// legacyFileError marks a metadata.json problem. SQLite failures are not wrapped
// in it, so the caller can still surface them as storage errors.
type legacyFileError struct{ err error }

func (e *legacyFileError) Error() string { return e.err.Error() }

func (e *legacyFileError) Unwrap() error { return e.err }

// New assembles session rules with explicitly supplied data sources.
func New(store Store, source Source, history HistoryReader, deviceID string, legacy LegacyAnnotations, repositories RepositorySupport) *Service {
	return &Service{store: store, source: source, content: history, deviceID: deviceID, legacy: legacy, repositories: repositories}
}

func (s *Service) DeviceSnapshotProvided(deviceID string) (bool, error) {
	if deviceID == "" {
		return true, nil
	}
	return s.store.DeviceSnapshotProvided(context.Background(), deviceID)
}

func (s *Service) DeviceSnapshotStates() (map[string]bool, error) {
	return s.store.DeviceSnapshotStates(context.Background())
}
