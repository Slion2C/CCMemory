package httpapi

import (
	"context"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/devices"
)

// attachCommand waits for the attachment.put command the Hub sends to the
// target Runner and replies with resolve.
func attachCommand(t *testing.T, commands chan devices.Presence, resolve func(devices.PromptAttachment)) {
	t.Helper()
	go func() {
		frame, ok := <-commands
		if !ok || frame.PromptAttachment == nil {
			return
		}
		result := *frame.PromptAttachment
		result.Path = "D:\\work\\.agentrepo\\attachments\\photo.png"
		resolve(result)
	}()
}

// TestPromptAttachmentCallbackRejectsOtherDevice is the P1-5 ownership seam: a
// Runner may only answer the materialize requests the Hub sent to it, so a
// forged attachment.result from another paired Runner must not resolve it.
func TestPromptAttachmentCallbackRejectsOtherDevice(t *testing.T) {
	server := &Server{}
	commands := make(chan devices.Presence, 1)
	server.registerPromptCommands("device-a", commands)
	defer server.unregisterPromptCommands("device-a", commands)
	attachCommand(t, commands, func(result devices.PromptAttachment) {
		// device-b knows the request ID but is not the target device.
		server.resolvePromptAttachment(result, "device-b")
	})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	result, err := server.materializePromptAttachment(ctx, "device-a", devices.PromptAttachment{
		RequestID: "att-hijack", SessionKey: "hub-one", RunID: "run-one",
		WorkspacePath: "D:\\work", SHA256: strings.Repeat("a", 64), Name: "photo.png",
	})
	if err == nil {
		t.Fatalf("forged callback resolved the request: %+v", result)
	}
	if result.Path != "" {
		t.Fatalf("forged callback returned a path: %+v", result)
	}
	if _, ok := takePendingAttachment(server, "att-hijack"); ok {
		t.Fatal("pending attachment ownership leaked after timeout")
	}
}

// TestPromptAttachmentCallbackRequiresAuthenticatedDevice pins fail-closed
// behavior for a control-loop call site that has not supplied the authenticated
// device identity yet.
func TestPromptAttachmentCallbackRequiresAuthenticatedDevice(t *testing.T) {
	server := &Server{}
	commands := make(chan devices.Presence, 1)
	server.registerPromptCommands("device-a", commands)
	defer server.unregisterPromptCommands("device-a", commands)
	attachCommand(t, commands, func(result devices.PromptAttachment) {
		server.resolvePromptAttachment(result)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	result, err := server.materializePromptAttachment(ctx, "device-a", devices.PromptAttachment{
		RequestID: "att-unauthenticated", SessionKey: "hub-one", RunID: "run-one",
		WorkspacePath: "D:\\work", SHA256: strings.Repeat("b", 64), Name: "photo.png",
	})
	if err == nil {
		t.Fatalf("unverified callback resolved the request: %+v", result)
	}
}

// TestPromptAttachmentCallbackAcceptsOwningDevice covers the positive path with
// the authenticated identity supplied.
func TestPromptAttachmentCallbackAcceptsOwningDevice(t *testing.T) {
	server := &Server{}
	commands := make(chan devices.Presence, 1)
	server.registerPromptCommands("device-a", commands)
	defer server.unregisterPromptCommands("device-a", commands)
	attachCommand(t, commands, func(result devices.PromptAttachment) {
		server.resolvePromptAttachment(result, "device-a")
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	result, err := server.materializePromptAttachment(ctx, "device-a", devices.PromptAttachment{
		RequestID: "att-ok", SessionKey: "hub-one", RunID: "run-one",
		WorkspacePath: "D:\\work", SHA256: strings.Repeat("c", 64), Name: "photo.png",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(result.Path, "photo.png") {
		t.Fatalf("path = %q", result.Path)
	}
}
