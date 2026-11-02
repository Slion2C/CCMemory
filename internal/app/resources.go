package app

import (
	"context"
	"path/filepath"

	"agentrepo/internal/agents"
	"agentrepo/internal/content"
	"agentrepo/internal/devices"
	"agentrepo/internal/sessions"
	"agentrepo/internal/storage/contentfs"
	"agentrepo/internal/storage/gitmeta"
	"agentrepo/internal/storage/sessionfs"
	"agentrepo/internal/storage/sqlite"
)

type resources struct {
	*sessions.Service
	db      *sqlite.Store
	blobs   *content.Blobs
	devices *devices.Devices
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
		source = sessionfs.Source{Catalog: sessionfs.New(roots, agents.Transcripts()...), Directory: sqlite.Source{Store: st, DeviceID: st.DeviceID(), LocalOnly: true}}
	}
	var deviceHub *devices.Devices
	if !local && !readOnly {
		deviceHub = devices.NewDevices(st, nil)
	}
	support := sessions.RepositorySupport{Enrich: gitmeta.Enrich}
	if deviceHub != nil {
		support.Online = deviceHub.Online
		support.Refreshed = deviceHub.BroadcastRefresh
	}
	svc := sessions.New(st, source, sessionfs.HistoryReader{Adapters: agents.Transcripts()}, st.DeviceID(), sessionfs.LegacyAnnotations{File: filepath.Join(dir, "metadata.json")}, support)
	blobs := content.NewBlobs(st, contentfs.New(dir))
	if !readOnly {
		_, _ = blobs.CleanupExpired(context.Background())
	}
	return &resources{Service: svc, db: st, blobs: blobs, devices: deviceHub}, nil
}

func (r *resources) Close() error { return r.db.Close() }
