package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const internalDiagnostic = "private-storage-diagnostic C:\\secret\\agentrepo.db"

// A 5xx must answer one generic message and keep the detailed cause in the
// server log; store paths and diagnostics never travel to a remote client.
func TestInternalFailuresDoNotEchoDiagnostics(t *testing.T) {
	dir := &countingSessionDirectory{listErr: errors.New(internalDiagnostic)}
	srv := &Server{Sessions: dir, AllowedHosts: Hosts("7433")}
	cases := []struct {
		method string
		path   string
		body   string
		want   string
	}{
		{http.MethodGet, "/api/sessions", "", "无法读取会话目录"},
		{http.MethodPost, "/api/refresh", "{}", "无法刷新目录"},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Host = "127.0.0.1:7433"
		if tc.method != http.MethodGet {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("%s %s = %d %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		var failure map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &failure); err != nil {
			t.Fatalf("%s error body is not JSON: %q", tc.path, rec.Body.String())
		}
		if failure["error"] != tc.want {
			t.Fatalf("%s error = %q, want generic %q", tc.path, failure["error"], tc.want)
		}
		if strings.Contains(rec.Body.String(), "private-storage-diagnostic") || strings.Contains(rec.Body.String(), "secret") {
			t.Fatalf("%s leaked internal diagnostics: %s", tc.path, rec.Body.String())
		}
	}
}
