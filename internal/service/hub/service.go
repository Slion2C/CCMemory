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
	"agentrepo/internal/repository/gitmeta"
	"agentrepo/internal/repository/hubdb"
	"agentrepo/internal/repository/local"
)

// DatabasePath is the SQLite file under a data directory. WAL and SHM files
// are created beside it by SQLite.
func DatabasePath(dataDir string) string {
	return filepath.Join(dataDir, "hub", "agentrepo.db")
}

// Service is the in-process Hub. Its source decides where the directory comes
// from: local mode scans the native homes, hub mode serves the persisted
// snapshot. Attributes and the legacy import are Hub-owned in both modes, so
// the rest of the service has no mode branch.
type Service struct {
	store    *hubdb.Store
	source   source
	content  content
	deviceID string
	legacy   string

	mu            sync.Mutex
	legacyChecked bool
	legacyProblem error
	// beforePersist is invoked with the scanned sessions while mu is held,
	// before ReplaceDirectory. Nil in production.
	beforePersist func([]model.Session)

	auth    *Authenticator
	devices *Devices
	blobs   *Blobs
	events  *EventBroker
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
func OpenLocal(dataDir string, roots []model.Root) (*Service, error) {
	svc, err := open(dataDir)
	if err != nil {
		return nil, err
	}
	svc.source = catalogSource{catalog: local.New(roots), store: svc.store}
	return svc, nil
}

// OpenHub opens the database without a native scanner. Directory rows are the
// ones local mode last persisted.
func OpenHub(dataDir string) (*Service, error) {
	svc, err := open(dataDir)
	if err != nil {
		return nil, err
	}
	svc.source = persistedSource{store: svc.store, deviceID: svc.deviceID}
	return svc, nil
}

// OpenHubReadOnly opens an existing hub database without changing it. Offline
// verification uses this so a restored backup is inspected, not repaired.
func OpenHubReadOnly(dataDir string) (*Service, error) {
	st, err := hubdb.OpenReadOnly(DatabasePath(dataDir))
	if err != nil {
		return nil, err
	}
	svc := &Service{
		store:    st,
		content:  fileContent{},
		deviceID: st.DeviceID(),
		legacy:   filepath.Join(dataDir, "metadata.json"),
	}
	svc.blobs = NewBlobs(dataDir, st)
	svc.events = NewEventBroker()
	return svc, nil
}

func open(dataDir string) (*Service, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("无法创建数据目录：%w", err)
	}
	st, err := hubdb.Open(DatabasePath(dataDir))
	if err != nil {
		return nil, err
	}
	svc := &Service{
		store:    st,
		content:  fileContent{},
		deviceID: st.DeviceID(),
		legacy:   filepath.Join(dataDir, "metadata.json"),
	}
	svc.blobs = NewBlobs(dataDir, st)
	svc.events = NewEventBroker()
	// Expired staging directories are transient; drop them without delaying
	// startup if the filesystem is slow or read-only.
	_, _ = svc.blobs.CleanupExpired(context.Background())
	return svc, nil
}

// EnableAuth turns on hub login and the device registry. Local mode does not
// call it, so a nil authenticator stays the open loopback behavior.
func (s *Service) EnableAuth(password string) {
	s.auth = NewAuthenticator(s.store, password)
	if s.devices == nil {
		s.devices = NewDevices(s.store, nil)
	}
}

// Authenticator is nil unless EnableAuth ran.
func (s *Service) Authenticator() *Authenticator { return s.auth }

// DeviceHub is nil unless EnableAuth ran.
func (s *Service) DeviceHub() *Devices { return s.devices }

// Blobs is the content-addressed store attached to this service.
func (s *Service) Blobs() *Blobs { return s.blobs }

// SubscribeEvents returns the live event stream used by SSE clients.
func (s *Service) SubscribeEvents() (<-chan model.HubEvent, func()) {
	if s.events == nil {
		s.events = NewEventBroker()
	}
	return s.events.Subscribe()
}

// PublishEvent notifies live SSE subscribers after the database transaction
// has committed.
func (s *Service) PublishEvent(event model.HubEvent) {
	if s.events == nil {
		s.events = NewEventBroker()
	}
	s.events.Publish(event)
}

// EventRepoKey resolves the persisted repository identity for an event. It is
// presentation data only; authorization still runs through the complete
// session collection in AuthorizeEvent.
func (s *Service) EventRepoKey(deviceID, sessionKey string) string {
	items, _, err := s.List()
	if err != nil {
		return ""
	}
	for _, item := range items {
		if item.DeviceID == deviceID && (item.SyncKey == sessionKey || (item.SyncKey == "" && item.Key == sessionKey)) {
			return item.RepoKey
		}
	}
	return ""
}

// DeviceSnapshotProvided distinguishes a runner that has not sent its first
// complete snapshot from one that sent an empty snapshot.
func (s *Service) DeviceSnapshotProvided(deviceID string) (bool, error) {
	if deviceID == "" {
		return true, nil
	}
	return s.store.DeviceSnapshotProvided(context.Background(), deviceID)
}

// DeviceSnapshotStates returns the current-generation snapshot markers used
// by restricted blob callers to validate each persisted owner device.
func (s *Service) DeviceSnapshotStates() (map[string]bool, error) {
	return s.store.DeviceSnapshotStates(context.Background())
}

// VerifyContent cross-checks every blob reference against its physical file.
func (s *Service) VerifyContent(ctx context.Context) (VerifyReport, error) {
	return s.blobs.VerifyAll(ctx)
}

// SessionsFor lists the directory and drops sessions outside repos.
func (s *Service) SessionsFor(repos []string) ([]model.Session, string, error) {
	items, warning, err := s.List()
	if err != nil {
		return nil, "", err
	}
	return FilterSessions(items, repos), warning, nil
}

// Authorize applies the repository boundary to one session key.
func (s *Service) Authorize(repos []string, key string) (model.Session, bool, error) {
	items, _, err := s.List()
	if err != nil {
		return model.Session{}, false, err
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
	if FullAccess(repos) {
		return model.Session{}, false, nil
	}
	return Decide(repos, model.Session{}, false, nil, items)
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
func (s *Service) List() ([]model.Session, string, error) {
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
	out := make([]model.Session, len(items))
	for i, item := range items {
		out[i] = ApplyAnnotation(item, anns[item.Key])
	}
	return out, meta, nil
}

// Refresh asks the source for a new directory and persists it. A source with
// nothing to scan (hub mode) leaves the stored snapshot untouched.
func (s *Service) Refresh() ([]string, []model.WarningDetail, error) {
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
		items, workspaces := gitmeta.Enrich(context.Background(), s.deviceID, snap.Sessions)
		if err := s.store.ReplaceDirectory(context.Background(), s.deviceID, items, snap.Roots, workspaces); err != nil {
			return nil, nil, err
		}
	}
	if s.devices != nil {
		s.devices.BroadcastRefresh()
	}
	if snap.Warnings == nil {
		snap.Warnings = []string{}
	}
	if snap.Details == nil {
		snap.Details = []model.WarningDetail{}
	}
	return snap.Warnings, snap.Details, nil
}

// Get returns the native session. Attributes are applied by Apply, so history
// and terminal launch keep using the file path from the scan.
func (s *Service) Get(key string) (model.Session, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.source.Get(context.Background(), key)
}

// Roots returns configured native homes. Hub mode returns the roots last
// stored by a local refresh.
func (s *Service) Roots() []model.Root {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.source.Roots(context.Background())
}

// History returns one page of a session transcript. The second result reports
// whether the session is in the directory; the service does not hold the lock
// while reading, so a large page never delays a refresh.
func (s *Service) History(key string, before int64) (model.History, bool, error) {
	s.mu.Lock()
	item, ok, err := s.source.Get(context.Background(), key)
	s.mu.Unlock()
	if err != nil || !ok {
		return model.History{}, ok, err
	}
	if !s.IsLocalSession(item) {
		storageKey := item.SyncKey
		if storageKey == "" {
			storageKey = key
		}
		history, found, err := s.store.ReadPersistedHistory(context.Background(), item.DeviceID, storageKey, before)
		if err != nil || !found {
			return history, found, err
		}
		boundary, err := s.store.SyncBoundary(context.Background(), item.DeviceID, storageKey, s.devices != nil && s.devices.Online(item.DeviceID))
		if err != nil {
			return history, true, err
		}
		history.SyncState = &boundary
		history.SyncBoundary = &boundary
		return history, true, nil
	}
	history, err := s.content.History(context.Background(), item, before)
	return history, true, err
}

// Annotation returns the stored override. A corrupt legacy file does not
// fail the read; SetAnnotation is what refuses the write.
func (s *Service) Annotation(key string) (model.Annotation, error) {
	return s.store.Annotation(context.Background(), key)
}

// SetAnnotation persists one override in SQLite. metadata.json is never
// rewritten. A damaged legacy file refuses the write so it cannot be silently
// replaced, matching M1.0.
func (s *Service) SetAnnotation(key string, a model.Annotation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.reconcileLocked(true); err != nil {
		var lf *legacyFileError
		if errors.As(err, &lf) {
			return fmt.Errorf("%w，已停止保存以避免覆盖：%s。请修复或移走该文件后重试。",
				model.ErrMetadataCorrupt, s.legacy)
		}
		return err
	}
	return s.store.SetAnnotation(context.Background(), key, a)
}

// Apply overlays the stored override onto s.
func (s *Service) Apply(item model.Session) (model.Session, error) {
	a, err := s.store.Annotation(context.Background(), item.Key)
	if err != nil {
		return model.Session{}, err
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
	var data map[string]model.Annotation
	if err := json.Unmarshal(raw, &data); err != nil {
		s.legacyChecked = true
		s.legacyProblem = &legacyFileError{err: fmt.Errorf("%w：%s（%v）", model.ErrMetadataCorrupt, s.legacy, err)}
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
