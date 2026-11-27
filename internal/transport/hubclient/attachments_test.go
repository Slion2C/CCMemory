package hubclient

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// TestDownloadPromptAttachmentEscapesPathOnce is the P1-5 regression test: the
// request target must contain exactly one layer of escaping, so a session key
// that itself needs escaping still addresses the same Hub resource.
func TestDownloadPromptAttachmentEscapesPathOnce(t *testing.T) {
	const sha = "5555555555555555555555555555555555555555555555555555555555555555"
	sessionKey := "hub/session 中文"
	var gotPath, gotRawPath, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotRawPath = r.URL.Path, r.URL.RawPath
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte("image-bytes"))
	}))
	t.Cleanup(srv.Close)

	var body bytes.Buffer
	if err := (&ControlClient{HubURL: srv.URL}).DownloadPromptAttachment(context.Background(), "device-token", sessionKey, sha, &body); err != nil {
		t.Fatal(err)
	}
	wantPath := "/api/hub/sessions/" + sessionKey + "/attachments/" + sha
	if gotPath != wantPath {
		t.Fatalf("decoded path = %q, want %q", gotPath, wantPath)
	}
	wantRawPath := "/api/hub/sessions/" + url.PathEscape(sessionKey) + "/attachments/" + url.PathEscape(sha)
	if gotRawPath != wantRawPath {
		t.Fatalf("raw path = %q, want %q", gotRawPath, wantRawPath)
	}
	if !strings.Contains(gotRawPath, "session%20%E4%B8%AD%E6%96%87") || !strings.Contains(gotRawPath, "hub%2Fsession") {
		t.Fatalf("session key was not escaped once in the raw path: %q", gotRawPath)
	}
	if strings.Contains(gotRawPath, "%252F") {
		t.Fatalf("path separator was escaped twice: %q", gotRawPath)
	}
	if gotAuth != "Bearer device-token" {
		t.Fatalf("authorization = %q", gotAuth)
	}
	if body.String() != "image-bytes" {
		t.Fatalf("body = %q", body.String())
	}
}

// TestDownloadPromptAttachmentBoundsResponse proves an oversized Hub response is
// rejected instead of copied without a limit.
func TestDownloadPromptAttachmentBoundsResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(maxPromptAttachmentDownloadBytes+1))
		_, _ = w.Write(make([]byte, maxPromptAttachmentDownloadBytes+1))
	}))
	t.Cleanup(srv.Close)

	written := &countingWriter{limit: maxPromptAttachmentDownloadBytes + 1}
	err := (&ControlClient{HubURL: srv.URL}).DownloadPromptAttachment(context.Background(), "device-token", "hub-one",
		strings.Repeat("a", 64), written)
	if err == nil || !strings.Contains(err.Error(), "上限") {
		t.Fatalf("oversized download error = %v", err)
	}
	if written.count > maxPromptAttachmentDownloadBytes {
		t.Fatalf("oversized response wrote %d bytes", written.count)
	}
}

type countingWriter struct {
	count int
	limit int
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.count += len(p)
	if w.count > w.limit {
		return 0, io.ErrShortWrite
	}
	return len(p), nil
}
