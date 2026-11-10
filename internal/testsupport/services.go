package testsupport

import (
	"context"
	"path/filepath"
	"testing"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agents/codex"
	"agentrepo/internal/auth"
	"agentrepo/internal/catalog"
	"agentrepo/internal/content"
	"agentrepo/internal/devices"
	"agentrepo/internal/sessions"
	"agentrepo/internal/storage/gitmeta"
	"agentrepo/internal/storage/sessionfs"
	sqlite "agentrepo/internal/storage/sqlite"
)

type Service struct {
	*catalog.Service
	DB      *sqlite.Store
	DataDir string
	blobs   *content.Blobs
	auth    *auth.Authenticator
	devices *devices.Devices
}

func DatabasePath(dir string) string { return filepath.Join(dir, "hub", "agentrepo.db") }

func OpenHub(dir string) (*Service, error) { return open(dir, nil, false, false) }

func OpenHubReadOnly(dir string) (*Service, error) { return open(dir, nil, false, true) }

func OpenLocal(dir string, roots []sessions.Root) (*Service, error) {
	return open(dir, roots, true, false)
}

func open(dir string, roots []sessions.Root, local, readonly bool) (*Service, error) {
	var db *sqlite.Store
	var err error
	if readonly {
		db, err = sqlite.OpenReadOnly(DatabasePath(dir))
	} else {
		db, err = sqlite.Open(DatabasePath(dir))
	}
	if err != nil {
		return nil, err
	}
	var src sessions.Source = sqlite.Source{Store: db, DeviceID: db.DeviceID()}
	if local {
		src = sessionfs.Source{Catalog: sessionfs.New(roots, claude.Transcript{}, codex.Transcript{}), Directory: sqlite.Source{Store: db, DeviceID: db.DeviceID(), LocalOnly: true}}
	}
	fixture := &Service{DB: db, DataDir: dir, blobs: content.NewBlobs(db, dir)}
	support := sessions.RepositorySupport{Enrich: gitmeta.Enrich, Online: func(id string) bool {
		if fixture.devices != nil {
			return fixture.devices.Online(id)
		}
		return id == db.DeviceID()
	}, Refreshed: func() {
		if fixture.devices != nil {
			fixture.devices.BroadcastRefresh()
		}
	}}
	svc := catalog.New(db, src, sessionfs.HistoryReader{Adapters: []sessions.TranscriptAdapter{claude.Transcript{}, codex.Transcript{}}}, db.DeviceID(), sessionfs.LegacyAnnotations{File: filepath.Join(dir, "metadata.json")}, support)
	fixture.Service = svc
	return fixture, nil
}

func (s *Service) Close() error { return s.DB.Close() }

func (s *Service) EnableAuth(password string) {
	s.auth = auth.NewAuthenticator(s.DB, password)
	s.devices = devices.NewDevices(s.DB, nil)
}

func (s *Service) Authenticator() *auth.Authenticator { return s.auth }

func (s *Service) DeviceHub() *devices.Devices { return s.devices }

func (s *Service) Blobs() *content.Blobs { return s.blobs }

func (s *Service) VerifyContent(ctx context.Context) (content.VerifyReport, error) {
	return s.blobs.VerifyAll(ctx)
}

func OpenService(t *testing.T) *Service {
	t.Helper()
	s, e := OpenHub(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func OpenAuthStore(t *testing.T) *sqlite.Store { t.Helper(); s := OpenService(t); return s.DB }
