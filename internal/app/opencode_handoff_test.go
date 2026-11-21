package app

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestHubHandoffAcceptsOpenCodeSourceAndTarget(t *testing.T) {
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

	t.Run("accepts_opencode_target_and_reaches_source_lookup", func(t *testing.T) {
		status, raw := hubJSON(t, proc.info.Addr, http.MethodPost, "/api/hub/handoffs", cookie,
			`{"sourceLineageId":"lin-claude-1","targetDeviceId":"dev-b","targetCwd":"/repo/b","targetAgent":"opencode"}`)
		if status == http.StatusBadRequest && strings.Contains(string(raw), "不支持的目标 Agent") {
			t.Fatalf("opencode target was rejected as unsupported: %d (%s)", status, raw)
		}
	})

	t.Run("accepts_opencode_source_and_reaches_copy_lookup", func(t *testing.T) {
		createStatus, createRaw := hubJSON(t, proc.info.Addr, http.MethodPost, "/api/hub/sessions", cookie,
			`{"id":"lin-opencode-1","title":"OpenCode session","agent":"opencode"}`)
		if createStatus != http.StatusOK {
			t.Fatalf("create opencode session status = %d (%s), want 200", createStatus, createRaw)
		}

		status, raw := hubJSON(t, proc.info.Addr, http.MethodPost, "/api/hub/handoffs", cookie,
			`{"sourceLineageId":"lin-opencode-1","targetDeviceId":"dev-b","targetCwd":"/repo/b","targetAgent":"claude"}`)
		if status == http.StatusBadRequest && strings.Contains(string(raw), "不支持的源 Agent") {
			t.Fatalf("opencode source was rejected as unsupported: %d (%s)", status, raw)
		}

		sameStatus, sameRaw := hubJSON(t, proc.info.Addr, http.MethodPost, "/api/hub/handoffs", cookie,
			`{"sourceLineageId":"lin-opencode-1","targetDeviceId":"dev-b","targetCwd":"/repo/b","targetAgent":"opencode"}`)
		if sameStatus != http.StatusBadRequest {
			t.Fatalf("same-agent opencode status = %d (%s), want 400 Bad Request", sameStatus, sameRaw)
		}
	})
}
