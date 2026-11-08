package hubclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"
)

// These tests pin the optional expiresAt field of a part acknowledgement. The
// stored expiry moves only to a valid, later value, and a bad value never
// advances the cursor.

// Relative to this test process, not a calendar date that expires while the
// release suite is running. Production expiry checks must remain enabled.
var expiryBase = time.Now().UTC().Add(-time.Minute).Truncate(time.Second)

// expiryInitReply answers init with fixed CreatedAt and ExpiresAt values, so the
// tests control the window the part acknowledgement is checked against.
func expiryInitReply(raw []byte) (int, string) {
	var req struct {
		SHA256   string `json:"sha256"`
		Size     int64  `json:"size"`
		PartSize int64  `json:"partSize"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return http.StatusBadRequest, `{"error":"bad init"}`
	}
	part := req.PartSize
	if part <= 0 {
		part = 4
	}
	count := 0
	if req.Size > 0 {
		count = int((req.Size-1)/part + 1)
	}
	body, _ := json.Marshal(map[string]any{
		"uploadId": stepUploadID, "sha256": req.SHA256, "size": req.Size, "partSize": part,
		"partCount": count, "uploadedParts": []int{}, "deduplicated": false,
		"createdAt": expiryBase, "expiresAt": expiryBase.Add(time.Hour),
	})
	return http.StatusOK, string(body)
}

// expiryPartReply acknowledges a correct part with the given expiresAt JSON
// value. An empty value omits the field, as the Hub does when Status fails.
func expiryPartReply(expiresAt any) func(n int, raw []byte) (int, string) {
	return func(n int, raw []byte) (int, string) {
		sum := sha256.Sum256(raw)
		ack := map[string]any{"partNo": n, "sha256": hex.EncodeToString(sum[:]), "size": len(raw)}
		if expiresAt != "" {
			ack["expiresAt"] = expiresAt
		}
		body, _ := json.Marshal(ack)
		return http.StatusOK, string(body)
	}
}

func expiryStepOnce(t *testing.T, c *BlobClient, path string, data []byte, cur BlobUploadCursor) (BlobUploadCursor, error) {
	t.Helper()
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	next, _, err := c.UploadStep(context.Background(), path, blobDigest(data), int64(len(data)), meta, cur)
	return next, err
}

func TestPartAckExtendsStoredExpiryAndCopiesCursor(t *testing.T) {
	extended := expiryBase.Add(3 * time.Hour)
	fake := &stepFake{initReply: expiryInitReply, putReply: expiryPartReply(extended.Format(time.RFC3339Nano))}
	c := newStepFakeClient(t, fake)
	data := stepPattern(8)
	path := writeBlobPayload(t, data)
	cur, err := expiryStepOnce(t, c, path, data, BlobUploadCursor{})
	if err != nil {
		t.Fatal(err)
	}
	if !cur.ExpiresAt.Equal(expiryBase.Add(time.Hour)) {
		t.Fatalf("init expiry = %v", cur.ExpiresAt)
	}
	next, err := expiryStepOnce(t, c, path, data, cur)
	if err != nil {
		t.Fatalf("part 1: %v", err)
	}
	if !next.ExpiresAt.Equal(extended) || next.ExpiresAt.Location() != time.UTC {
		t.Fatalf("stored expiry = %v (%v), want the acknowledged %v in UTC", next.ExpiresAt, next.ExpiresAt.Location(), extended)
	}
	if !next.CreatedAt.Equal(cur.CreatedAt) || len(next.UploadedParts) != 1 || next.UploadedParts[0] != 1 {
		t.Fatalf("extended ack changed the upload layout: %+v", next)
	}
}

func TestPartAckWithoutExpiryRetainsStoredExpiry(t *testing.T) {
	// The default stepped fake keeps the Hub's part bookkeeping, so the real
	// part PUT is accepted. Its init expiry is the value that must survive.
	fake := &stepFake{}
	c := newStepFakeClient(t, fake)
	data := stepPattern(8)
	path := writeBlobPayload(t, data)
	cur, err := expiryStepOnce(t, c, path, data, BlobUploadCursor{})
	if err != nil {
		t.Fatal(err)
	}
	next, err := expiryStepOnce(t, c, path, data, cur)
	if err != nil {
		t.Fatalf("part 1 without expiresAt: %v", err)
	}
	if !next.ExpiresAt.Equal(cur.ExpiresAt) {
		t.Fatalf("old ack without the field changed expiry: %v -> %v", cur.ExpiresAt, next.ExpiresAt)
	}
	if len(next.UploadedParts) != 1 {
		t.Fatalf("part not recorded: %+v", next.UploadedParts)
	}
}

func TestPartAckExpiryNotAfterCreationKeepsCursor(t *testing.T) {
	fake := &stepFake{initReply: expiryInitReply, putReply: expiryPartReply(expiryBase.Add(-time.Minute).Format(time.RFC3339Nano))}
	c := newStepFakeClient(t, fake)
	data := stepPattern(8)
	path := writeBlobPayload(t, data)
	cur, err := expiryStepOnce(t, c, path, data, BlobUploadCursor{})
	if err != nil {
		t.Fatal(err)
	}
	before := stepJSON(t, cur)
	next, err := expiryStepOnce(t, c, path, data, cur)
	if !errors.Is(err, ErrBlobResponseInvalid) {
		t.Fatalf("expiry before creation: err = %v", err)
	}
	if stepJSON(t, next) != before || len(next.UploadedParts) != 0 {
		t.Fatalf("invalid expiry advanced the cursor: %s", stepJSON(t, next))
	}
}

func TestPartAckMalformedExpiryKeepsCursor(t *testing.T) {
	fake := &stepFake{initReply: expiryInitReply, putReply: expiryPartReply("not-a-time")}
	c := newStepFakeClient(t, fake)
	data := stepPattern(8)
	path := writeBlobPayload(t, data)
	cur, err := expiryStepOnce(t, c, path, data, BlobUploadCursor{})
	if err != nil {
		t.Fatal(err)
	}
	before := stepJSON(t, cur)
	next, err := expiryStepOnce(t, c, path, data, cur)
	if !errors.Is(err, ErrBlobResponseInvalid) {
		t.Fatalf("malformed expiry: err = %v", err)
	}
	if stepJSON(t, next) != before {
		t.Fatalf("malformed expiry advanced the cursor: %s", stepJSON(t, next))
	}
}
