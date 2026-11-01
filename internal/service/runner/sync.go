package runner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"time"

	"agentrepo/internal/model"
	"agentrepo/internal/repository/gitmeta"
	"agentrepo/internal/repository/local"
	"github.com/coder/websocket"
)

type workspaceSync struct {
	catalog  *local.Catalog
	deviceID string
	digest   [32]byte
}

func newWorkspaceSync(c *Client, deviceID string) *workspaceSync {
	roots := []model.Root{}
	if c.CodexHome != "" {
		roots = append(roots, model.Root{Agent: "codex", Home: c.CodexHome})
	}
	if c.ClaudeHome != "" {
		roots = append(roots, model.Root{Agent: "claude", Home: c.ClaudeHome})
	}
	return &workspaceSync{catalog: local.New(roots), deviceID: deviceID}
}

func (s *workspaceSync) send(ctx context.Context, conn *websocket.Conn, force bool) error {
	items, _ := s.catalog.Refresh()
	items, workspaces := gitmeta.Enrich(ctx, s.deviceID, items)
	// Observation times do not make an otherwise unchanged snapshot different.
	for i := range workspaces {
		workspaces[i].UpdatedAt = time.Time{}
	}
	frame := model.RunnerFrame{Type: "workspaces", Sessions: items, Workspaces: workspaces}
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
	if err := conn.Write(writeCtx, websocket.MessageText, body); err != nil {
		return err
	}
	s.digest = digest
	return nil
}
