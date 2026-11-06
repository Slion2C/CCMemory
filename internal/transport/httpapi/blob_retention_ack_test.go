package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	content "agentrepo/internal/content"
)

// statusFailingBlobs keeps every other content operation real but makes the
// best-effort metadata read fail, as a temporary store outage would.
type statusFailingBlobs struct{ ContentService }

func (statusFailingBlobs) Status(context.Context, string, content.BlobCaller) (content.UploadState, error) {
	return content.UploadState{}, errors.New("metadata store unavailable")
}

// A committed part's acknowledgement carries the upload's current expiry, so a
// client can renew its cursor without another request.
func TestBlobPartAckCarriesHubExpiry(t *testing.T) {
	srv, _ := newBlobServer(t)
	token := pairBlobDevice(t, srv, "dev-ack-expiry", []string{"/work/a"})
	data := []byte("0123456789")
	state := blobInit(t, srv, token, map[string]any{
		"sha256": blobSHAOf(data), "size": 10, "partSize": 4, "project": "/work/a",
	})
	rec := blobPutPart(t, srv, token, state.UploadID, 1, data[:4])
	if rec.Code != http.StatusOK {
		t.Fatalf("part 1 = %d %s", rec.Code, rec.Body.String())
	}
	var ack struct {
		PartNo    int        `json:"partNo"`
		SHA256    string     `json:"sha256"`
		Size      int64      `json:"size"`
		ExpiresAt *time.Time `json:"expiresAt"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ack); err != nil {
		t.Fatal(err)
	}
	if ack.PartNo != 1 || ack.SHA256 != blobSHAOf(data[:4]) || ack.Size != 4 {
		t.Fatalf("ack = %s", rec.Body.String())
	}
	if ack.ExpiresAt == nil {
		t.Fatalf("ack has no expiresAt: %s", rec.Body.String())
	}
	if ack.ExpiresAt.Before(state.ExpiresAt) {
		t.Fatalf("ack expiry %v is before the upload's expiry %v", *ack.ExpiresAt, state.ExpiresAt)
	}
}

// The metadata read is not part of the commit. When it fails, the part is still
// acknowledged as a success with no expiry field, and the upload still completes.
func TestBlobPartAckSurvivesStatusFailure(t *testing.T) {
	srv, _ := newBlobServer(t)
	srv.Blobs = statusFailingBlobs{ContentService: srv.Blobs}
	token := pairBlobDevice(t, srv, "dev-ack-status", []string{"/work/a"})
	data := []byte("0123456789")
	state := blobInit(t, srv, token, map[string]any{
		"sha256": blobSHAOf(data), "size": 10, "partSize": 4, "project": "/work/a",
	})
	for n := 1; n <= state.PartCount; n++ {
		start := (n - 1) * 4
		end := min(start+4, len(data))
		rec := blobPutPart(t, srv, token, state.UploadID, n, data[start:end])
		if rec.Code != http.StatusOK {
			t.Fatalf("committed part %d reported as %d %s", n, rec.Code, rec.Body.String())
		}
		var ack map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &ack); err != nil {
			t.Fatal(err)
		}
		if _, ok := ack["expiresAt"]; ok {
			t.Fatalf("expiresAt present although the metadata read failed: %s", rec.Body.String())
		}
	}
	if rec := blobComplete(t, srv, token, state.UploadID); rec.Code != http.StatusOK {
		t.Fatalf("complete after metadata failure = %d %s", rec.Code, rec.Body.String())
	}
}

// A client written before expiresAt existed reads only the fields it knows. The
// extra field must not change its decoding or its check of the acknowledgement.
func TestLegacyAckReaderIgnoresExpiryField(t *testing.T) {
	srv, _ := newBlobServer(t)
	token := pairBlobDevice(t, srv, "dev-ack-legacy", []string{"/work/a"})
	data := []byte("0123456789")
	state := blobInit(t, srv, token, map[string]any{
		"sha256": blobSHAOf(data), "size": 10, "partSize": 4, "project": "/work/a",
	})
	rec := blobPutPart(t, srv, token, state.UploadID, 1, data[:4])
	if rec.Code != http.StatusOK {
		t.Fatalf("part 1 = %d %s", rec.Code, rec.Body.String())
	}
	var legacy struct {
		PartNo int    `json:"partNo"`
		SHA256 string `json:"sha256"`
		Size   int64  `json:"size"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &legacy); err != nil {
		t.Fatalf("legacy decode failed: %v", err)
	}
	if legacy.PartNo != 1 || legacy.SHA256 != blobSHAOf(data[:4]) || legacy.Size != 4 {
		t.Fatalf("legacy view = %+v", legacy)
	}
}
