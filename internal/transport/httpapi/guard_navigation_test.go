package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func guardCall(s *Server, method, path, site, mode, dest string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, nil)
	request.Host = "127.0.0.1:7433"
	if site != "" {
		request.Header.Set("Sec-Fetch-Site", site)
	}
	if mode != "" {
		request.Header.Set("Sec-Fetch-Mode", mode)
	}
	if dest != "" {
		request.Header.Set("Sec-Fetch-Dest", dest)
	}
	recorder := httptest.NewRecorder()
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	s.guard(next).ServeHTTP(recorder, request)
	return recorder
}

func TestGuardAllowsOnlyPageNavigationsAcrossSites(t *testing.T) {
	s := &Server{AllowedHosts: Hosts("7433")}
	for _, site := range []string{"same-site", "cross-site"} {
		if got := guardCall(s, http.MethodGet, "/", site, "navigate", "document"); got.Code != http.StatusOK {
			t.Fatalf("%s navigation = %d %s", site, got.Code, got.Body.String())
		}
	}
	// API calls still cannot be made from another origin.
	for _, request := range []struct {
		method, path, site, mode, dest string
	}{
		{http.MethodGet, "/api/status", "same-site", "", ""},
		{http.MethodGet, "/api/status", "same-site", "cors", "empty"},
		{http.MethodGet, "/api/client-policy?remoteOnly=1", "cross-site", "navigate", "document"},
		{http.MethodPost, "/api/new", "same-site", "navigate", "document"},
	} {
		if got := guardCall(s, request.method, request.path, request.site, request.mode, request.dest); got.Code != http.StatusForbidden {
			t.Fatalf("%s %s (%s/%s) = %d", request.method, request.path, request.mode, request.dest, got.Code)
		}
	}
}
