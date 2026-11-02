package app

import (
	"context"
	"path/filepath"

	"agentrepo/internal/agents"
	"agentrepo/internal/content"
	"agentrepo/internal/sessions"
	"agentrepo/internal/storage/contentfs"
	"agentrepo/internal/storage/sessionfs"
	"agentrepo/internal/storage/sqlite"
)

type resources struct {
	*sessions.Service
	db    *sqlite.Store
	blobs *content.Blobs
}

func databasePath(dir string) string { return filepath.Join(dir, "hub", "agentrepo.db") }

func openResources(dir string, roots []sessions.Root, local, readOnly bool) (*resources, error) {
	var st *sqlite.Store
	var err error
	if readOnly {
		st, err = sqlite.OpenReadOnly(databasePath(dir))
	} else {
		st, err = sqlite.Open(databasePath(dir))
	}
	if err != nil {
		return nil, err
	}
	var source sessions.Source = sqlite.Source{Store: st, DeviceID: st.DeviceID()}
	if local {
		source = sessionfs.Source{Catalog: sessionfs.New(roots, agents.Transcripts()...)}
	}
	svc := sessions.New(st, source, sessionfs.HistoryReader{Adapters: agents.Transcripts()}, st.DeviceID(), sessionfs.LegacyAnnotations{File: filepath.Join(dir, "metadata.json")})
	blobs := content.NewBlobs(st, contentfs.New(dir))
	if !readOnly {
		_, _ = blobs.CleanupExpired(context.Background())
	}
	return &resources{Service: svc, db: st, blobs: blobs}, nil
}

func (r *resources) Close() error { return r.db.Close() }
