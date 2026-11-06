package runner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"time"

	"agentrepo/internal/devices"
	"agentrepo/internal/sessions"
)

// workspaceSync publishes the Runner's discovered sessions and workspaces on the
// control channel. History bodies travel through ProtocolRunner, so this type
// carries no history cursor.
type workspaceSync struct {
	source     WorkspaceSource
	deviceID   string
	redactText func(string) string
	digest     [32]byte
}

func newWorkspaceSync(c *Client, deviceID string) *workspaceSync {
	return &workspaceSync{source: c.Source, deviceID: deviceID, redactText: c.RedactText}
}

func (s *workspaceSync) send(ctx context.Context, conn Control, force bool) error {
	items, workspaces := []sessions.Session{}, []sessions.RepoWorkspace{}
	if s.source != nil {
		var err error
		items, workspaces, err = s.source.Snapshot(ctx, s.deviceID)
		if err != nil {
			return err
		}
	}
	for i := range items {
		if s.redactText != nil {
			items[i].Title = s.redactText(items[i].Title)
		}
	}
	// Observation times do not make an otherwise unchanged snapshot different.
	for i := range workspaces {
		workspaces[i].UpdatedAt = time.Time{}
	}
	frame := devices.Presence{Type: "workspaces", Sessions: items, Workspaces: workspaces}
	body, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(body)
	if !force && digest == s.digest {
		return nil
	}
	for i := range frame.Workspaces {
		frame.Workspaces[i].UpdatedAt = time.Now().UTC()
	}
	body, err = json.Marshal(frame)
	if err != nil {
		return err
	}
	writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := conn.Send(writeCtx, devices.Presence(frame)); err != nil {
		return err
	}
	s.digest = digest
	return nil
}
