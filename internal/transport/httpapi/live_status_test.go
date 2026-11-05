package httpapi

import (
	"agentrepo/internal/sessions/lineage"
	"net/http"
	"strings"
	"testing"
)

func TestLiveStatusHTTPRejectsUnknownFieldsRawOversizeAndForeignRead(t *testing.T) {
	srv, st, cleanup := newHistoryServer(t, t.TempDir())
	defer cleanup()
	srv.Protocol = lineage.New(st, lineage.Options{})
	cookie := loginAdmin(t, srv)
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"version":1,"action":"live.status.report","requestId":"x","diagnostic":{"secretPath":"x"}}`, 400},
		{strings.Repeat(" ", 4200) + `{"version":1,"action":"live.status.report","requestId":"x"}`, 413},
	} {
		res := hubCall(t, srv, http.MethodPost, "/api/hub/protocol/actions", "", tc.body, "http://127.0.0.1:7433", headerCookie(cookie))
		if res.Code != tc.want {
			t.Fatalf("status=%d want=%d", res.Code, tc.want)
		}
	}
	res := hubCall(t, srv, http.MethodGet, "/api/hub/protocol/lineages/foreign/live-status", "", "", "", headerCookie(cookie))
	if res.Code != 404 {
		t.Fatalf("foreign=%d", res.Code)
	}
}
