package sqlite

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

// Two projection rebases start two generations. Their items carry the generation,
// manifest digest and baseline they were accepted under, so paging and search can
// tell the generations apart. They must not read as one continuous history.
func TestLiveRebasesKeepGenerationProvenance(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)

	m1, _ := f.projectionManifest(claim, "gen1-p1", 1, true, lineage.LiveCursor{}, "first generation alpha")
	q1 := f.liveRequest(claim, lineage.KindProjection, "gen1-p1", m1, true, "")
	f.stage(q1)
	f.apply(q1)

	m2, _ := f.projectionManifest(claim, "gen2-p1", 2, true, lineage.LiveCursor{}, "second generation beta")
	q2 := f.liveRequest(claim, lineage.KindProjection, "gen2-p1", m2, true, "")
	f.stage(q2)
	f.apply(q2)

	page := f.items(lineage.KindProjection)
	if len(page.Items) != 2 {
		t.Fatalf("items = %d, want one per generation", len(page.Items))
	}
	first, second := page.Items[0], page.Items[1]
	if first.Generation != 1 || second.Generation != 2 {
		t.Fatalf("generations = %d, %d; want 1, 2", first.Generation, second.Generation)
	}
	if first.ManifestSHA256 != q1.Live.Object.SHA256 || second.ManifestSHA256 != q2.Live.Object.SHA256 {
		t.Fatal("items must name the manifest they were accepted from")
	}
	if first.ManifestSHA256 == second.ManifestSHA256 {
		t.Fatal("two generations cannot share a manifest digest")
	}

	hits, err := f.svc.LiveSearch(context.Background(), actor(f.a), "x0", "generation", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits.Hits) != 2 {
		t.Fatalf("search hits = %d, want 2", len(hits.Hits))
	}
	gens := map[int64]bool{}
	for _, h := range hits.Hits {
		gens[h.Generation] = true
	}
	if !gens[1] || !gens[2] {
		t.Fatalf("search must return both generations with their provenance: %+v", hits.Hits)
	}
}

// A later delta must keep the baseline start of its head. Changing it is refused.
// The same start is accepted, and the head keeps it.
func TestLiveDeltaKeepsBaselineStart(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	base := digestOf([]byte("baseline manifest for start"))
	f.liveCheckpoint(claim, "ckpt-start", base)
	f.putObject(base, 17, "a", "codex:session", "checkpoint-manifest")
	scope1 := []byte("{\"n\":1}\n")
	m1 := f.deltaManifest(claim, "start-d1", base, 0, int64(len(scope1)), scope1)
	q1 := f.liveRequest(claim, lineage.KindDelta, "start-d1", m1, true, "ckpt-start")
	f.stage(q1)
	f.putObject(digestOf(scope1), int64(len(scope1)), "a", "codex:session", "event-delta-scope")
	f.apply(q1)

	scope2 := []byte("{\"n\":2}\n")
	var bad lineage.LiveDeltaManifest
	raw := f.deltaManifest(claim, "start-d2", base, int64(len(scope1)), int64(len(scope1)+len(scope2)), scope2)
	mustUnmarshal(t, raw, &bad)
	bad.BaseOffset = 999
	q2bad := f.liveRequest(claim, lineage.KindDelta, "start-d2", mustMarshal(t, bad), false, "")
	f.stage(q2bad)
	f.putObject(digestOf(scope2), int64(len(scope2)), "a", "codex:session", "event-delta-scope")
	f.reject(q2bad, lineage.ErrConflict)

	good := f.deltaManifest(claim, "start-d2", base, int64(len(scope1)), int64(len(scope1)+len(scope2)), scope2)
	q2 := f.liveRequest(claim, lineage.KindDelta, "start-d2", good, false, "")
	f.stage(q2)
	f.apply(q2)
	items := f.items(lineage.KindDelta).Items
	if len(items) != 2 {
		t.Fatalf("delta items = %d", len(items))
	}
	for _, it := range items {
		if it.BaseOffset != 0 {
			t.Fatalf("every delta must keep the baseline start 0: %+v", it)
		}
	}
}

// Malformed offsets and placeholder digests are refused before anything is stored.
func TestLiveDeltaRefusesNegativeOffsetsAndBadDigests(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	base := digestOf([]byte("baseline manifest for validation"))
	f.liveCheckpoint(claim, "ckpt-valid", base)
	f.putObject(base, 17, "a", "codex:session", "checkpoint-manifest")
	scope := []byte("{}\n")
	f.putObject(digestOf(scope), int64(len(scope)), "a", "codex:session", "event-delta-scope")

	cases := map[string]func(*lineage.LiveDeltaManifest){
		"negative base offset": func(m *lineage.LiveDeltaManifest) { m.BaseOffset = -1 },
		"negative from offset": func(m *lineage.LiveDeltaManifest) { m.FromOffset = -1; m.RawSize = m.ToOffset + 1 },
		"invalid from prefix":  func(m *lineage.LiveDeltaManifest) { m.FromPrefix = "not-a-digest" },
		"empty from prefix":    func(m *lineage.LiveDeltaManifest) { m.FromPrefix = "" },
		"invalid file head":    func(m *lineage.LiveDeltaManifest) { m.FileHeadHash = "file-head" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			var m lineage.LiveDeltaManifest
			mustUnmarshal(t, f.deltaManifest(claim, "bad-"+strings.ReplaceAll(name, " ", "-"), base, 0, int64(len(scope)), scope), &m)
			mutate(&m)
			q := f.liveRequest(claim, lineage.KindDelta, "bad-"+strings.ReplaceAll(name, " ", "-"), mustMarshal(t, m), true, "ckpt-valid")
			f.stage(q)
			f.reject(q, lineage.ErrConflict)
		})
	}
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func mustUnmarshal(t *testing.T, raw []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatal(err)
	}
}
