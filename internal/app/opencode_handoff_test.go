package app

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestHubHandoffRejectsOpenCodeSourceAndTarget(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	proc := start(t, ctx, Config{
		Kind:    Hub,
		Port:    0,
		DataDir: t.TempDir(),
		Assets:  testAssets(),
		HubConfig: HubConfig{
			AdminPassword: hubPassword,
		},
	})
	defer func() {
		cancel()
		proc.wait(t)
	}()

	cookie := loginAdmin(t, proc.info.Addr)

	t.Run("rejects_opencode_target", func(t *testing.T) {
		status, raw := hubJSON(t, proc.info.Addr, http.MethodPost, "/api/hub/handoffs", cookie,
			`{"sourceLineageId":"lin-claude-1","targetDeviceId":"dev-b","targetCwd":"/repo/b","targetAgent":"opencode"}`)
		if status != http.StatusBadRequest {
			t.Fatalf("status = %d (%s), want 400 Bad Request", status, raw)
		}
		if !strings.Contains(string(raw), "opencode") {
			t.Fatalf("error body = %s, want mention of opencode", raw)
		}
	})

	t.Run("rejects_opencode_source", func(t *testing.T) {
		createStatus, createRaw := hubJSON(t, proc.info.Addr, http.MethodPost, "/api/hub/sessions", cookie,
			`{"id":"lin-opencode-1","title":"OpenCode session","agent":"opencode"}`)
		if createStatus != http.StatusOK {
			t.Fatalf("create opencode session status = %d (%s), want 200", createStatus, createRaw)
		}

		status, raw := hubJSON(t, proc.info.Addr, http.MethodPost, "/api/hub/handoffs", cookie,
			`{"sourceLineageId":"lin-opencode-1","targetDeviceId":"dev-b","targetCwd":"/repo/b","targetAgent":"claude"}`)
		if status != http.StatusBadRequest {
			t.Fatalf("status = %d (%s), want 400 Bad Request", status, raw)
		}
		if !strings.Contains(string(raw), "opencode") {
			t.Fatalf("error body = %s, want mention of opencode", raw)
		}
	})
}
