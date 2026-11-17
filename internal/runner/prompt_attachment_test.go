package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/devices"
)

type promptTransport struct{ data []byte }

func (promptTransport) Pair(context.Context, devices.PairInput) (string, error) {
	return "", nil
}

func (promptTransport) Connect(context.Context, string) (Control, error) {
	return nil, nil
}

func (p promptTransport) DownloadPromptAttachment(_ context.Context, _, _, _ string, w io.Writer) error {
	_, err := w.Write(p.data)
	return err
}

func TestHandlePromptAttachmentWritesVerifiedFile(t *testing.T) {
	workspace := t.TempDir()
	data := []byte("image-bytes")
	sum := sha256.Sum256(data)
	client := &Client{Transport: promptTransport{data: data}}
	result := client.handlePromptAttachment(context.Background(), "token", devices.PromptAttachment{
		RequestID:     "att-test",
		SessionKey:    "hub-one",
		WorkspacePath: workspace,
		SHA256:        hex.EncodeToString(sum[:]),
		Name:          "photo.png",
	})
	if result.Error != "" {
		t.Fatal(result.Error)
	}
	want := filepath.Join(workspace, ".agentrepo", "attachments", hex.EncodeToString(sum[:])[:12]+"-photo.png")
	if result.Path != want {
		t.Fatalf("path = %q, want %q", result.Path, want)
	}
	raw, err := os.ReadFile(want)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != string(data) {
		t.Fatalf("content = %q", raw)
	}
}
