package statetest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	codex "agentrepo/internal/agents/codex"
	agentstate "agentrepo/internal/agentstate"
	"agentrepo/internal/sessions"
)

type codexChainFixture struct {
	session sessions.Session
	paths   []string
	data    []string
	nodes   []codex.CodexChainNode
}

func newCodexChainFixture(t *testing.T) *codexChainFixture {
	t.Helper()
	home := t.TempDir()
	ids := []string{testSessionID, "aaaaaaaa-1111-4222-8333-444455556666", "bbbbbbbb-1111-4222-8333-444455556666"}
	logical := []string{
		"archived_sessions/rollout-2026-10-28T10-00-00-" + ids[0] + ".jsonl",
		"sessions/2026/10/29/rollout-2026-10-29T10-00-00-" + ids[0] + "_" + ids[1] + ".jsonl",
		"sessions/2026/11/01/rollout-2026-11-01T10-00-00-" + ids[0] + "_" + ids[2] + ".jsonl",
	}
	fixture := &codexChainFixture{}
	for i, path := range logical {
		var base *codex.CodexHistoryPosition
		if i > 0 {
			base = &codex.CodexHistoryPosition{ThreadID: ids[i-1], EndOrdinal: uint64(i * 4), EndByteOffset: prefixOffset(t, fixture.data[i-1], uint64(i*4))}
		}
		// Force inherited byte offsets to shrink across a decimal digit boundary.
		cwd := testCWD + strings.Repeat(`\parent-长路径`, 300*(i+1))
		node := codex.CodexChainNode{Path: path, RolloutID: ids[i], SessionID: ids[0], CWD: cwd, Version: "0.166.0", Base: base}
		meta := map[string]any{"id": ids[0], "cwd": cwd, "cli_version": "0.166.0", "history_mode": "paginated", "originator": "codex_cli_rs", "source": "cli", "timestamp": "2026-11-01T10:00:00Z", "model_provider": "openai"}
		if base != nil {
			meta["history_base"] = base
		}
		record := func(ord int, typ string, payload any) string {
			b := mustJSON(t, map[string]any{"ordinal": ord, "type": typ, "payload": payload, "timestamp": "2026-11-01T10:00:00Z"})
			// Preserve significant serialization choices outside edited spans.
			return strings.Replace(string(b), `"ordinal":`, `"opaque": 1.2300, "ordinal":`, 1) + "\r\n"
		}
		start := i * 4
		data := record(start, "session_meta", meta) + record(start+1, "turn_context", map[string]any{"cwd": cwd, "model": "test-model", "effort": "high", "nested": map[string]string{"cwd": cwd}}) +
			record(start+2, "response_item", map[string]any{"type": "message", "role": "user", "content": []any{map[string]string{"type": "input_text", "text": "用户消息-" + strconv.Itoa(i)}}}) +
			record(start+3, "response_item", map[string]any{"type": "function_call", "call_id": "call-" + strconv.Itoa(i), "name": "exec_command", "arguments": `{"cwd":"E:\\old","command":"历史正文"}`})
		// Both tails lie beyond the prefixes inherited by their children.
		data += record(start+4, "compacted", map[string]any{"message": "完整压缩状态-" + strconv.Itoa(i), "replacement_history": []any{map[string]string{"type": "message", "role": "assistant", "content": "保留工具结果"}}})
		data += record(start+5, "turn_context", map[string]any{"cwd": cwd + `\later-worktree`, "model": "other-model"})
		data += record(start+6, "response_item", map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]string{"type": "output_text", "text": "未被继承但必须保留的尾部-" + strconv.Itoa(i)}}})
		full := filepath.Join(home, filepath.FromSlash(path))
		writeTestFile(t, full, data)
		fixture.paths = append(fixture.paths, full)
		fixture.data = append(fixture.data, data)
		fixture.nodes = append(fixture.nodes, node)
	}
	fixture.session = sessions.Session{Agent: codex.CodexAgent, ID: ids[0], Key: sessions.Key(codex.CodexAgent, ids[0]), Home: home, File: fixture.paths[2], CWD: fixture.nodes[2].CWD}
	return fixture
}

// This independent oracle measures actual record terminators and ordinals. It
// intentionally does not use the production rewrite or dependency code.
func prefixOffset(t *testing.T, data string, end uint64) uint64 {
	t.Helper()
	if end == 0 {
		return 0
	}
	var offset uint64
	for _, line := range strings.SplitAfter(data, "\n") {
		offset += uint64(len(line))
		if strings.TrimSpace(line) == "" {
			continue
		}
		var r struct {
			Ordinal uint64 `json:"ordinal"`
		}
		if json.Unmarshal([]byte(line), &r) != nil {
			t.Fatal("bad fixture JSON")
		}
		if r.Ordinal+1 == end {
			return offset
		}
	}
	t.Fatalf("fixture has no boundary for ordinal %d", end)
	return 0
}

func expectedCodexRelocation(t *testing.T, data, target string, newBaseOffset *uint64) string {
	t.Helper()
	var out strings.Builder
	for _, line := range strings.SplitAfter(data, "\n") {
		if strings.TrimSpace(line) == "" {
			out.WriteString(line)
			continue
		}
		var r struct {
			Type    string `json:"type"`
			Payload struct {
				CWD  string                      `json:"cwd"`
				Base *codex.CodexHistoryPosition `json:"history_base"`
			} `json:"payload"`
		}
		if json.Unmarshal([]byte(line), &r) != nil {
			t.Fatal("bad fixture")
		}
		if r.Type == "session_meta" || r.Type == "turn_context" {
			line = strings.Replace(line, `"cwd":`+string(mustJSON(t, r.Payload.CWD)), `"cwd":`+string(mustJSON(t, target)), 1)
		}
		if r.Type == "session_meta" && newBaseOffset != nil {
			line = strings.Replace(line, `"end_byte_offset":`+strconv.FormatUint(r.Payload.Base.EndByteOffset, 10), `"end_byte_offset":`+strconv.FormatUint(*newBaseOffset, 10), 1)
		}
		out.WriteString(line)
	}
	return out.String()
}

func TestCodexHistoryChainPreservesEveryFileAndRebasesOffsets(t *testing.T) {
	f := newCodexChainFixture(t)
	writeTestFile(t, filepath.Join(f.session.Home, "auth.json"), `{"token":"must-not-copy"}`)
	before := fileSnapshot(t, f.session.Home)
	cas := newFakeCAS(t)
	r, err := testStateEngine().Export(context.Background(), f.session, cas.upload)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, fileSnapshot(t, f.session.Home)) {
		t.Fatal("source bytes or mtime changed")
	}
	pkg, err := codex.DecodeCodexPackage(r.Manifest.AgentData)
	if err != nil || len(pkg.Nodes) != 3 {
		t.Fatalf("closure: %+v %v", pkg, err)
	}
	if len(r.Manifest.Files) != 3 || len(cas.uploads) != 4 {
		t.Fatalf("wrong package size: %+v", r.Manifest.Files)
	}
	for _, file := range r.Manifest.Files {
		blob := readTestFile(t, filepath.Join(cas.dir, file.SHA256))
		want := readTestFile(t, filepath.Join(f.session.Home, filepath.FromSlash(file.Path)))
		if blob != want {
			t.Fatal("CAS object cropped or modified the original file")
		}
	}
	manifest, err := testStateEngine().ReadManifest(r.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := testStateEngine().Stage(context.Background(), manifest, t.TempDir(), cas.fetch)
	if err != nil {
		t.Fatal(err)
	}
	target := targetFor(t, t.TempDir())
	target.AgentVersion = "0.166.0"
	targetBefore := fileSnapshot(t, target.Home)
	plan, err := testStateEngine().PlanRestore(manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(targetBefore, fileSnapshot(t, target.Home)) {
		t.Fatal("planning wrote target files")
	}
	if len(plan.Files) != 3 {
		t.Fatal("missing dependencies")
	}
	var expected []string
	digitCountChanged := false
	for i, n := range pkg.Nodes {
		if plan.Files[i].Logical != n.Path {
			t.Fatal("dependency order is not deepest-first")
		}
		var offset *uint64
		if n.Base != nil {
			o := prefixOffset(t, expected[i-1], n.Base.EndOrdinal)
			offset = &o
			if o == n.Base.EndByteOffset {
				t.Fatal("fixture did not exercise changed offsets")
			}
			digitCountChanged = digitCountChanged || len(strconv.FormatUint(o, 10)) != len(strconv.FormatUint(n.Base.EndByteOffset, 10))
		}
		expected = append(expected, expectedCodexRelocation(t, f.data[i], plan.Target.CWD, offset))
		if i < 2 && !strings.Contains(plan.Files[i].Dst, "archived_sessions") {
			t.Fatal("dependency must not appear as a new active session")
		}
	}
	if !digitCountChanged {
		t.Fatal("fixture did not exercise changed offset digit counts")
	}
	if err := testStateEngine().ApplyRestore(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	for i, file := range plan.Files {
		got := readTestFile(t, file.Dst)
		if got != expected[i] {
			t.Fatalf("file %d lost content or changed bytes outside cwd/base offset", i)
		}
		if !strings.Contains(got, "未被继承但必须保留的尾部-"+strconv.Itoa(i)) {
			t.Fatal("discarded records beyond inherited prefix")
		}
		if strings.Count(got, "\r\n") != strings.Count(f.data[i], "\r\n") {
			t.Fatal("record count or CRLF changed")
		}
	}
	if err := testStateEngine().ApplyRestore(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	again, err := testStateEngine().PlanRestore(manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range again.Files {
		if !file.Skip {
			t.Fatal("repeated restore was not idempotent")
		}
	}
	catalog := newCatalog([]sessions.Root{{Agent: codex.CodexAgent, Home: target.Home}})
	items, _ := catalog.Refresh()
	if len(items) != 1 || items[0].ID != f.session.ID || items[0].CWD != plan.Target.CWD {
		t.Fatalf("unexpected active sessions: %+v", items)
	}
	if !reflect.DeepEqual(before, fileSnapshot(t, f.session.Home)) {
		t.Fatal("restore modified the source")
	}
}

func TestCodexHistoryChainRejectsBrokenDependenciesBeforeUpload(t *testing.T) {
	cases := []struct {
		name   string
		change func(*testing.T, *codexChainFixture)
		want   error
	}{
		{"missing base", func(t *testing.T, f *codexChainFixture) {
			if err := os.Remove(f.paths[0]); err != nil {
				t.Fatal(err)
			}
		}, codex.ErrCodexDependency},
		{"ambiguous base", func(t *testing.T, f *codexChainFixture) {
			writeTestFile(t, filepath.Join(f.session.Home, "sessions", "2026", "10", "28", filepath.Base(f.paths[0])), f.data[0])
		}, codex.ErrCodexDependency},
		{"cycle", func(t *testing.T, f *codexChainFixture) {
			base := codex.CodexHistoryPosition{ThreadID: f.nodes[2].RolloutID, EndOrdinal: 0, EndByteOffset: 0}
			writeTestFile(t, f.paths[0], strings.Replace(f.data[0], `"history_mode":`, `"history_base":`+string(mustJSON(t, base))+`,"history_mode":`, 1))
		}, codex.ErrCodexDependency},
		{"middle of record", func(t *testing.T, f *codexChainFixture) {
			p := f.nodes[2].Base
			writeTestFile(t, f.paths[2], strings.Replace(f.data[2], `"end_byte_offset":`+strconv.FormatUint(p.EndByteOffset, 10), `"end_byte_offset":`+strconv.FormatUint(p.EndByteOffset-1, 10), 1))
		}, codex.ErrCodexDependency},
		{"ordinal disagrees with offset", func(t *testing.T, f *codexChainFixture) {
			writeTestFile(t, f.paths[2], strings.Replace(f.data[2], `"end_ordinal_exclusive":8`, `"end_ordinal_exclusive":9`, 1))
		}, codex.ErrCodexDependency},
		{"offset beyond EOF", func(t *testing.T, f *codexChainFixture) {
			p := f.nodes[2].Base
			writeTestFile(t, f.paths[2], strings.Replace(f.data[2], `"end_byte_offset":`+strconv.FormatUint(p.EndByteOffset, 10), `"end_byte_offset":999999999`, 1))
		}, codex.ErrCodexDependency},
		{"corrupt unreferenced tail", func(t *testing.T, f *codexChainFixture) { writeTestFile(t, f.paths[0], f.data[0]+`{"type":`) }, agentstate.ErrIncompleteTranscript},
		{"ordinal gap in tail", func(t *testing.T, f *codexChainFixture) {
			writeTestFile(t, f.paths[0], strings.Replace(f.data[0], `"ordinal":6`, `"ordinal":7`, 1))
		}, agentstate.ErrIncompleteTranscript},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newCodexChainFixture(t)
			tc.change(t, f)
			before := fileSnapshot(t, f.session.Home)
			cas := newFakeCAS(t)
			_, err := testStateEngine().Export(context.Background(), f.session, cas.upload)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if len(cas.uploads) != 0 {
				t.Fatal("broken closure was uploaded")
			}
			if !reflect.DeepEqual(before, fileSnapshot(t, f.session.Home)) {
				t.Fatal("failed export modified source")
			}
		})
	}
}

func TestCodexHistoryChainRejectsMissingOrAlteredStagedBase(t *testing.T) {
	f := newCodexChainFixture(t)
	cas := newFakeCAS(t)
	r, err := testStateEngine().Export(context.Background(), f.session, cas.upload)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := testStateEngine().Stage(context.Background(), r.Manifest, t.TempDir(), cas.fetch)
	if err != nil {
		t.Fatal(err)
	}
	pkg, _ := codex.DecodeCodexPackage(r.Manifest.AgentData)
	base := pkg.Nodes[0].Path
	target := targetFor(t, t.TempDir())
	target.AgentVersion = "0.166.0"
	before := fileSnapshot(t, target.Home)
	path := staged.Files[base]
	delete(staged.Files, base)
	if _, err := testStateEngine().PlanRestore(r.Manifest, staged, target); !errors.Is(err, agentstate.ErrInvalidManifest) {
		t.Fatalf("missing stage: %v", err)
	}
	staged.Files[base] = path
	writeTestFile(t, path, "changed")
	if _, err := testStateEngine().PlanRestore(r.Manifest, staged, target); !errors.Is(err, agentstate.ErrDigestMismatch) {
		t.Fatalf("changed stage: %v", err)
	}
	if !reflect.DeepEqual(before, fileSnapshot(t, target.Home)) {
		t.Fatal("invalid package wrote target")
	}
}

func TestCodexHistoryChainDetectsAncestorChangedAfterItsUpload(t *testing.T) {
	f := newCodexChainFixture(t)
	cas := newFakeCAS(t)
	upload := func(ctx context.Context, path, kind string) (string, error) {
		digest, err := cas.upload(ctx, path, kind)
		// Lexicographic upload order puts the archived ancestor first.
		if path == f.paths[2] {
			writeTestFile(t, f.paths[0], strings.Replace(f.data[0], "用户消息-0", "变更消息-0", 1))
		}
		return digest, err
	}
	_, err := testStateEngine().Export(context.Background(), f.session, upload)
	if !errors.Is(err, agentstate.ErrSourceChanged) {
		t.Fatalf("mixed snapshot accepted: %v", err)
	}
	for _, kind := range cas.uploads {
		if kind == agentstate.KindManifest {
			t.Fatal("published a mixed snapshot manifest")
		}
	}
}

func TestCodexHistoryChainManifestCannotOmitAnAncestor(t *testing.T) {
	f := newCodexChainFixture(t)
	cas := newFakeCAS(t)
	r, err := testStateEngine().Export(context.Background(), f.session, cas.upload)
	if err != nil {
		t.Fatal(err)
	}
	pkg, _ := codex.DecodeCodexPackage(r.Manifest.AgentData)
	for i, file := range r.Manifest.Files {
		if file.Path == pkg.Nodes[0].Path {
			r.Manifest.Files = append(r.Manifest.Files[:i:i], r.Manifest.Files[i+1:]...)
			break
		}
	}
	if err := testStateEngine().ValidateManifest(r.Manifest); !errors.Is(err, agentstate.ErrInvalidManifest) {
		t.Fatalf("missing ancestor accepted: %v", err)
	}
	pkg.Nodes = pkg.Nodes[1:]
	r.Manifest.AgentData = mustJSON(t, pkg)
	if err := testStateEngine().ValidateManifest(r.Manifest); !errors.Is(err, agentstate.ErrInvalidManifest) {
		t.Fatalf("broken graph accepted: %v", err)
	}
}

func TestCodexHistoryChainZeroBytePrefix(t *testing.T) {
	f := newCodexChainFixture(t)
	// Inherit the middle file's own ancestor but none of its local records.
	data := strings.Replace(f.data[2], `"end_byte_offset":`+strconv.FormatUint(f.nodes[2].Base.EndByteOffset, 10), `"end_byte_offset":0`, 1)
	data = strings.Replace(data, `"end_ordinal_exclusive":8`, `"end_ordinal_exclusive":4`, 1)
	for ord := 8; ord <= 14; ord++ {
		data = strings.Replace(data, `"ordinal":`+strconv.Itoa(ord), `"ordinal":`+strconv.Itoa(ord-4), 1)
	}
	writeTestFile(t, f.paths[2], data)
	cas := newFakeCAS(t)
	r, err := testStateEngine().Export(context.Background(), f.session, cas.upload)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := testStateEngine().Stage(context.Background(), r.Manifest, t.TempDir(), cas.fetch)
	if err != nil {
		t.Fatal(err)
	}
	target := targetFor(t, t.TempDir())
	target.AgentVersion = "0.166.0"
	plan, err := testStateEngine().PlanRestore(r.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := testStateEngine().ApplyRestore(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	meta, err := codex.ReadCodexMeta(plan.Files[2].Dst)
	if err != nil {
		t.Fatal(err)
	}
	base, err := codex.ParseCodexBase(meta.HistoryBase)
	if err != nil || base.EndByteOffset != 0 {
		t.Fatalf("empty prefix changed: %+v %v", base, err)
	}
	if !bytes.Contains([]byte(readTestFile(t, plan.Files[1].Dst)), []byte("未被继承但必须保留的尾部-1")) {
		t.Fatal("empty inherited prefix caused physical file cropping")
	}
}

func TestCodexHistoryChainFailureLeavesOnlyArchivedDependencies(t *testing.T) {
	f := newCodexChainFixture(t)
	cas := newFakeCAS(t)
	r, err := testStateEngine().Export(context.Background(), f.session, cas.upload)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := testStateEngine().Stage(context.Background(), r.Manifest, t.TempDir(), cas.fetch)
	if err != nil {
		t.Fatal(err)
	}
	target := targetFor(t, t.TempDir())
	target.AgentVersion = "0.166.0"
	plan, err := testStateEngine().PlanRestore(r.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	original := readTestFile(t, plan.Files[1].Source)
	writeTestFile(t, plan.Files[1].Source, "incomplete")
	if err := testStateEngine().ApplyRestore(context.Background(), plan); err == nil {
		t.Fatal("changed dependency accepted")
	}
	if _, err := os.Stat(plan.Files[0].Dst); err != nil {
		t.Fatal("fixture did not exercise interruption after first dependency")
	}
	if _, err := os.Stat(plan.Files[2].Dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("main record published before dependencies finished")
	}
	catalog := newCatalog([]sessions.Root{{Agent: codex.CodexAgent, Home: target.Home}})
	items, _ := catalog.Refresh()
	if len(items) != 0 {
		t.Fatalf("partial package became an active session: %+v", items)
	}
	writeTestFile(t, plan.Files[1].Source, original)
	if err := testStateEngine().ApplyRestore(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	items, _ = catalog.Refresh()
	if len(items) != 1 {
		t.Fatalf("retry did not publish exactly one session: %+v", items)
	}
}

func TestCodexIndependentLegacyManifestRemainsRestorable(t *testing.T) {
	r, staged, target := codexExportStaged(t)
	r.Manifest.AgentData = nil
	if err := testStateEngine().ValidateManifest(r.Manifest); err != nil {
		t.Fatal(err)
	}
	plan, err := testStateEngine().PlanRestore(r.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := testStateEngine().ApplyRestore(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
}
