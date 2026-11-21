package httpapi

import (
	"context"
	"testing"
	"time"

	"agentrepo/internal/devices"
)

func TestMaterializePromptAttachmentRoundTrip(t *testing.T) {
	server := &Server{}
	commands := make(chan devices.Presence, 1)
	server.registerPromptCommands("device-a", commands)
	defer server.unregisterPromptCommands("device-a", commands)
	go func() {
		frame := <-commands
		if frame.PromptAttachment == nil {
			return
		}
		result := *frame.PromptAttachment
		result.Path = "D:\\work\\.agentrepo\\attachments\\abc-photo.png"
		server.resolvePromptAttachment(result)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	result, err := server.materializePromptAttachment(ctx, "device-a", devices.PromptAttachment{
		RequestID:     "att-one",
		SessionKey:    "hub-one",
		WorkspacePath: "D:\\work",
		SHA256:        "a",
		Name:          "photo.png",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Path != "D:\\work\\.agentrepo\\attachments\\abc-photo.png" {
		t.Fatalf("path = %q", result.Path)
	}
}

func TestImageMIMEAndAttachmentName(t *testing.T) {
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	if got := imageMIME(png); got != "image/png" {
		t.Fatalf("png mime = %q", got)
	}
	if got := imageMIME([]byte("<svg></svg>")); got != "" {
		t.Fatalf("svg must be rejected, got %q", got)
	}
	if got := cleanAttachmentName("../a/photo.png"); got != "photo.png" {
		t.Fatalf("cleaned name = %q", got)
	}
}
