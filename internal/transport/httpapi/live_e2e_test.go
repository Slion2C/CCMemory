package httpapi

import (
	content "agentrepo/internal/content"
	"agentrepo/internal/storage/contentfs"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/transport/hubclient"
)

// e2eDigest is the SHA-256 hex digest the Hub uses as a CAS address.
func e2eDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// e2eChain reproduces the Hub's live chain: SHA-256 of prev, a newline, and the element.
func e2eChain(prev, element string) string {
	return e2eDigest([]byte(prev + "\n" + element))
}

// TestLivePublishEndToEndOverHTTP drives the real httpapi server, the sqlite store,
// BlobClient uploads and ControlClient publishes. Every receipt comes from the Hub.
// The test covers a manual checkpoint put, a projection rebase with no checkpoint, a
// delta rebase against that checkpoint, a dependency whose size must match its CAS
// bytes, a lost-receipt replay, and paged reads and search. The canonical head is
// checked after each live publish. This test does not claim a native resume.
func TestLivePublishEndToEndOverHTTP(t *testing.T) {
	data := t.TempDir()
	srv, st, cleanup := newHistoryServer(t, data)
	defer cleanup()
	srv.Blobs = content.NewBlobs(st, contentfs.New(data))
	srv.Protocol = lineage.New(st, lineage.Options{})
	token := pairBlobDevice(t, srv, "e2e-device", []string{"git:host/org/repo"})
	server := httptest.NewServer(srv.Handler())
	defer server.Close()
	srv.AllowedHosts[strings.TrimPrefix(server.URL, "http://")] = true
	client := &hubclient.ControlClient{HubURL: server.URL}
	ctx := context.Background()

	const lineageID, copyID = "e2e0", "e2e-copy"
	runtime := lineage.Runtime{DeviceID: "e2e-device", ID: "rt-e2e", MachineID: "m-e2e"}
	seq := 0
	request := func(action string) lineage.Request {
		seq++
		return lineage.Request{Version: lineage.Version, Action: action, RequestID: fmt.Sprintf("e2e-%s-%d", action, seq), Runtime: runtime, LineageID: lineageID, Copy: lineage.Copy{ID: copyID}}
	}
	apply := func(q lineage.Request) lineage.Result {
		t.Helper()
		result, err := client.ProtocolAction(ctx, token, q)
		if err != nil {
			t.Fatalf("%s: %v", q.Action, err)
		}
		return result
	}
	runtime = *apply(request("runtime.register")).Runtime
	q := request("lineage.create")
	q.RepoKey = "git:host/org/repo"
	apply(q)
	q = request("copy.register")
	q.Copy = lineage.Copy{ID: copyID, DeviceID: runtime.DeviceID, HomeID: "home-e2e", FileInstanceID: "file-e2e", NativeKey: "codex:session", LineageID: lineageID}
	apply(q)
	q = request("observer.register")
	q.Base, q.LocalHead, q.WantLease = lineage.EmptyHead(), lineage.EmptyHead(), true
	claim := apply(q).State.Lease.Claim
	empty := lineage.EmptyHead()

	// upload stores bytes as a CAS object of the given kind through BlobClient, and
	// checks that the Hub returns the digest of the bytes it was given.
	upload := func(raw []byte, kind string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "object")
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		bc := &hubclient.BlobClient{HubURL: server.URL, Token: token, LineageID: lineageID, CopyID: copyID, Project: "/work/e2e", Attempts: 2}
		digest, err := bc.Upload(ctx, path, hubclient.BlobMeta{Project: "/work/e2e", SessionKey: "device:e2e-device:codex:session", Kind: kind})
		if err != nil {
			t.Fatalf("upload %s: %v", kind, err)
		}
		if digest != e2eDigest(raw) {
			t.Fatalf("upload %s digest %s, want %s", kind, digest, e2eDigest(raw))
		}
		return digest
	}

	// A manual full checkpoint: its manifest is a CAS object, and checkpoint.put
	// makes the Hub store it for this copy.
	checkpointManifest := []byte(`{"format":"e2e-checkpoint-manifest"}`)
	manifestSHA := upload(checkpointManifest, "checkpoint-manifest")
	checkpoint := lineage.Checkpoint{
		ID: "ckpt-e2e", Claim: claim, CoversThrough: empty, Manifest: manifestSHA, Objects: []string{manifestSHA},
		Recoverability: "partial", CaptureMode: "live",
		NativeCut: lineage.NativeCut{Offset: 0, Records: 0, Hash: empty.Hash, AdapterVersion: "e2e"},
	}
	put := request("checkpoint.put")
	put.Claim = claim
	put.Checkpoint = &checkpoint
	apply(put)

	// Projection rebase: a generation with no checkpoint, history-only text.
	projectionRaw := e2eProjection(t, claim, "e2e-p1", "e2e searchable projection text")
	upload(projectionRaw, "history-projection")
	canonicalBefore := e2eHead(t, ctx, client, token, lineageID)
	pq := request("live.publish")
	pq.Claim = claim
	pq.ExpectedHead = empty
	pq.Live = lineage.NewLivePublish(lineage.KindProjection, "e2e-p1", projectionRaw, true, "")
	receipt, err := client.ProtocolLivePublish(ctx, token, pq)
	if err != nil {
		t.Fatalf("projection publish: %v", err)
	}
	if receipt.BatchID != "e2e-p1" || receipt.Kind != lineage.KindProjection || receipt.Authority != lineage.AuthorityHistoryOnly ||
		receipt.Canonical || receipt.Recoverable || receipt.Records != 1 || receipt.Offset != 10 {
		t.Fatalf("projection receipt from the Hub: %+v", receipt)
	}

	// A lost receipt is replayed with the identical request. The Hub returns the
	// stored receipt and applies nothing twice.
	replay, err := client.ProtocolLivePublish(ctx, token, pq)
	if err != nil || replay != receipt {
		t.Fatalf("replay of the same projection: %+v %v, want %+v", replay, err, receipt)
	}

	// Delta rebase against the checkpoint. A changed companion goes out as a
	// sanitized object, and the manifest must carry its uploaded size.
	scope := []byte("{\"n\":1}\n")
	scopeSHA := upload(scope, "event-delta-scope")
	companion := []byte("sanitized companion")
	companionSHA := upload(companion, "event-delta-dep")
	wrongSize := lineage.LiveDependency{Logical: "settings.json", RawSHA256: e2eDigest([]byte("raw settings")), SHA256: companionSHA, Size: int64(len(companion)) + 1}
	bad := e2eDelta(claim, "e2e-d-bad", manifestSHA, scope, scopeSHA, wrongSize)
	upload(bad, "event-delta")
	badQ := request("live.publish")
	badQ.Claim = claim
	badQ.ExpectedHead = empty
	badQ.Live = lineage.NewLivePublish(lineage.KindDelta, "e2e-d-bad", bad, true, checkpoint.ID)
	if _, err := client.ProtocolLivePublish(ctx, token, badQ); err == nil {
		t.Fatal("a dependency whose size differs from its CAS object must be refused")
	}

	good := lineage.LiveDependency{Logical: "settings.json", RawSHA256: e2eDigest([]byte("raw settings")), SHA256: companionSHA, Size: int64(len(companion))}
	deltaRaw := e2eDelta(claim, "e2e-d1", manifestSHA, scope, scopeSHA, good)
	upload(deltaRaw, "event-delta")
	dq := request("live.publish")
	dq.Claim = claim
	dq.ExpectedHead = empty
	dq.Live = lineage.NewLivePublish(lineage.KindDelta, "e2e-d1", deltaRaw, true, checkpoint.ID)
	dr, err := client.ProtocolLivePublish(ctx, token, dq)
	if err != nil {
		t.Fatalf("delta publish: %v", err)
	}
	if dr.Kind != lineage.KindDelta || dr.Authority != lineage.AuthorityPartial || dr.Canonical || dr.Recoverable || dr.Offset != int64(len("native bytes of e2e-d1")) {
		t.Fatalf("delta receipt from the Hub: %+v", dr)
	}

	// Reads: paged items by kind, and search over projected text.
	page, err := client.ProtocolLiveItems(ctx, token, lineageID, lineage.KindProjection, 0, 10)
	if err != nil || len(page.Items) != 1 || page.Authority != lineage.AuthorityHistoryOnly {
		t.Fatalf("projection page: %+v %v", page, err)
	}
	dpage, err := client.ProtocolLiveItems(ctx, token, lineageID, lineage.KindDelta, 0, 10)
	if err != nil || len(dpage.Items) != 1 || dpage.Authority != lineage.AuthorityPartial {
		t.Fatalf("delta page: %+v %v", dpage, err)
	}
	hits, err := client.ProtocolLiveSearch(ctx, token, lineageID, "searchable", 10)
	if err != nil || len(hits.Hits) != 1 {
		t.Fatalf("search: %+v %v", hits, err)
	}

	// Live publishing never moved the canonical head.
	if after := e2eHead(t, ctx, client, token, lineageID); after != canonicalBefore {
		t.Fatalf("canonical head moved from %+v to %+v", canonicalBefore, after)
	}
}

// e2eHead reads the canonical HistoryHead through the Hub's state route.
func e2eHead(t *testing.T, ctx context.Context, client *hubclient.ControlClient, token, lineageID string) lineage.Head {
	t.Helper()
	state, err := client.ProtocolState(ctx, token, lineageID)
	if err != nil {
		t.Fatal(err)
	}
	return state.HistoryHead
}

// e2eProjection builds one rebase projection manifest with a single record.
func e2eProjection(t *testing.T, claim lineage.Claim, batch, text string) []byte {
	t.Helper()
	empty := lineage.EmptyHead()
	raw := e2eDigest([]byte(batch + "\x00" + text))
	m := lineage.LiveProjectionManifest{
		Schema: lineage.LiveProjectionSchema, Mode: lineage.LiveProjectionMode, BatchID: batch, SourceKey: "codex:session",
		Generation: 1, FileHead: e2eDigest([]byte("e2e-file-head")), Rebase: true,
		Fence: lineage.LiveFence{LeaseID: claim.LeaseID, ClaimEpoch: claim.Epoch, RuntimeGeneration: claim.Runtime.Generation, HeadRecords: empty.Records, HeadHash: empty.Hash},
		Records: []lineage.LiveProjectionRecord{{RecordID: "rec-" + raw[:16], Offset: 0, EndOffset: 10, RawHash: raw,
			Messages: []sessions.SyncedMessage{{Role: "user", Kind: "text", Text: text}}}},
		End: lineage.LiveCursor{Offset: 10, Records: 1, Head: e2eChain("", raw)},
	}
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// e2eDelta builds one delta manifest whose scope and dependency objects are given.
func e2eDelta(claim lineage.Claim, batch, base string, scope []byte, scopeSHA string, dep lineage.LiveDependency) []byte {
	empty := lineage.EmptyHead()
	raw := []byte("native bytes of " + batch)
	m := lineage.LiveDeltaManifest{
		Schema: lineage.LiveDeltaSchema, Mode: lineage.LiveDeltaMode, Recoverable: lineage.LiveDeltaRecoverable, BatchID: batch,
		LineageID: "e2e0", CopyID: "e2e-copy", BaseManifest: base, BaseOffset: 0, FromOffset: 0, ToOffset: int64(len(raw)),
		FromPrefix: e2eDigest(nil), FileHeadHash: e2eDigest([]byte("e2e-file-head")), RawSHA256: e2eDigest(raw), RawSize: int64(len(raw)),
		ScopeSHA256: scopeSHA, ScopeSize: int64(len(scope)), DependencyUpdates: []lineage.LiveDependency{dep},
		Fence: lineage.LiveFence{LeaseID: claim.LeaseID, ClaimEpoch: claim.Epoch, RuntimeGeneration: claim.Runtime.Generation, HeadRecords: empty.Records, HeadHash: empty.Hash},
	}
	out, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	return out
}
