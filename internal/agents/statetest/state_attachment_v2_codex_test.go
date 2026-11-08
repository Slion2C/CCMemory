package statetest

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	codex "agentrepo/internal/agents/codex"
	agentstate "agentrepo/internal/agentstate"
	"agentrepo/internal/sessions"
)

func appendCodexAttachmentRecord(t *testing.T, path string, imagePath, audioPath string) {
	t.Helper()
	content := []any{}
	if imagePath != "" {
		content = append(content, map[string]any{"type": "local_image", "path": imagePath})
	}
	if audioPath != "" {
		content = append(content, map[string]any{"type": "local_audio", "path": audioPath})
	}
	line, err := json.Marshal(map[string]any{
		"timestamp": "2026-11-01T04:00:02Z",
		"type":      "response_item",
		"payload":   map[string]any{"type": "message", "role": "user", "content": content},
	})
	if err != nil {
		t.Fatal(err)
	}
	attachAuditAppend(t, path, string(line))
}

func codexRestoredAttachmentPaths(t *testing.T, path string, record int) []string {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(readTestFile(t, path), "\n"), "\n")
	if record >= len(lines) {
		t.Fatalf("record %d missing", record)
	}
	var decoded struct {
		Payload struct {
			Content []struct {
				Type string `json:"type"`
				Path string `json:"path"`
			} `json:"content"`
		} `json:"payload"`
	}
	if err := json.Unmarshal([]byte(lines[record]), &decoded); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, item := range decoded.Payload.Content {
		if item.Type == "local_image" || item.Type == "local_audio" {
			out = append(out, item.Path)
		}
	}
	return out
}

func fileSnapshotEqual(t *testing.T, a, b map[string]string) bool {
	t.Helper()
	if len(a) != len(b) {
		return false
	}
	for path, value := range a {
		if b[path] != value {
			return false
		}
	}
	return true
}

func TestAttachmentV2CodexExportRestoreRewritesDeclaredPaths(t *testing.T) {
	root := t.TempDir()
	imageBytes := []byte("\x89PNG-codex-image")
	audioBytes := []byte("RIFF-codex-audio")
	imagePath := writeAttachment(t, root, filepath.Join("图片", "截图.png"), imageBytes)
	audioPath := writeAttachment(t, root, filepath.Join("录音.wav"), audioBytes)

	session, _ := codexFixture(t)
	// The fixture has a blank line plus five records; the appended one is 6.
	appendCodexAttachmentRecord(t, session.File, imagePath, audioPath)
	engine := newAttachmentEngine(t, []string{root}, nil)
	sourceBefore := fileSnapshot(t, root)

	cas := newFakeCAS(t)
	result, err := engine.Export(context.Background(), session, cas.upload)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Manifest.Attachments) != 2 || len(result.Manifest.References) != 2 {
		t.Fatalf("attachments = %+v refs = %+v", result.Manifest.Attachments, result.Manifest.References)
	}
	for _, ref := range result.Manifest.References {
		if ref.Record != 6 {
			t.Fatalf("reference record = %d", ref.Record)
		}
	}
	if !fileSnapshotEqual(t, sourceBefore, fileSnapshot(t, root)) {
		t.Fatal("export modified attachment sources")
	}

	staged, err := engine.Stage(context.Background(), result.Manifest, t.TempDir(), cas.fetch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(staged.Root) })
	target := targetFor(t, t.TempDir())
	target.AgentVersion = "0.166.0"
	plan, err := engine.PlanRestore(result.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Files[0].Kind != agentstate.KindAttachment || plan.Files[1].Kind != agentstate.KindAttachment {
		t.Fatalf("attachments must land first: %+v", plan.Files)
	}
	if plan.Files[len(plan.Files)-1].Kind != agentstate.KindTranscript {
		t.Fatalf("main transcript must be last: %+v", plan.Files)
	}
	targetByAttachment := map[string]string{}
	for _, attachment := range result.Manifest.Attachments {
		targetByAttachment[attachment.Path] = attachmentPlanFile(t, plan, attachment.Path).Dst
	}
	if err := engine.ApplyRestore(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	mainDst := plan.Files[len(plan.Files)-1].Dst
	gotPaths := codexRestoredAttachmentPaths(t, mainDst, 6)
	wantPaths := []string{}
	for _, ref := range result.Manifest.References {
		wantPaths = append(wantPaths, targetByAttachment[ref.Attachment])
	}
	if len(gotPaths) != len(wantPaths) {
		t.Fatalf("restored paths = %v want %v", gotPaths, wantPaths)
	}
	for i := range wantPaths {
		if gotPaths[i] != wantPaths[i] {
			t.Fatalf("restored paths = %v want %v", gotPaths, wantPaths)
		}
	}
	for _, attachment := range result.Manifest.Attachments {
		data := readTestFile(t, targetByAttachment[attachment.Path])
		switch attachment.MIME {
		case "image/png":
			if data != string(imageBytes) {
				t.Fatalf("image bytes differ")
			}
		case "audio/wav":
			if data != string(audioBytes) {
				t.Fatalf("audio bytes differ")
			}
		}
	}
	if !strings.Contains(readTestFile(t, mainDst), `"cwd":`+string(mustJSON(t, plan.Target.CWD))) {
		t.Fatal("restored cwd was not relocated")
	}
}

// writeSmallCodexChain writes a two-file paginated chain in which the parent
// base contains a local attachment. Its child base offset is measured from the
// exact parent bytes, so any later patch-length error changes the expected cut.
func writeSmallCodexChain(t *testing.T, home, imagePath string) sessions.Session {
	t.Helper()
	const stableID = testSessionID
	const parentRolloutID = "aaaaaaaa-1111-4222-8333-444455556666"
	const childRolloutID = "bbbbbbbb-1111-4222-8333-444455556666"
	record := func(ordinal int, typ string, payload any) string {
		line, err := json.Marshal(map[string]any{
			"timestamp": "2026-11-01T10:00:00Z",
			"ordinal":   ordinal,
			"type":      typ,
			"payload":   payload,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Non-canonical number formatting outside edited spans must survive.
		return strings.Replace(string(line), `"ordinal":`, `"opaque": 1.2300, "ordinal":`, 1) + "\n"
	}
	parentData := record(0, "session_meta", map[string]any{
		"id": parentRolloutID, "cwd": testCWD, "cli_version": "0.166.0",
		"history_mode": "paginated",
		"originator":   "codex_cli_rs", "source": "cli",
	}) + record(1, "turn_context", map[string]any{
		"cwd":    testCWD,
		"attach": map[string]any{"type": "local_image", "path": imagePath},
	}) + record(2, "response_item", map[string]any{
		"type": "message", "role": "user", "content": []any{map[string]string{"type": "input_text", "text": "parent tail"}},
	})
	parentLogical := "archived_sessions/rollout-2026-10-28T10-00-00-" + parentRolloutID + ".jsonl"
	writeTestFile(t, filepath.Join(home, filepath.FromSlash(parentLogical)), parentData)
	baseOffset := prefixOffset(t, parentData, 2)

	childData := record(2, "session_meta", map[string]any{
		"id": stableID, "cwd": testCWD, "cli_version": "0.166.0",
		"history_mode": "paginated",
		"history_base": map[string]any{
			"thread_id": parentRolloutID, "end_ordinal_exclusive": 2, "end_byte_offset": baseOffset,
		},
		"originator": "codex_cli_rs", "source": "cli",
	}) + record(3, "turn_context", map[string]any{"cwd": testCWD}) +
		record(4, "response_item", map[string]any{
			"type": "message", "role": "assistant", "content": []any{map[string]string{"type": "output_text", "text": "child"}},
		})
	childLogical := "sessions/2026/11/01/rollout-2026-11-01T10-00-00-" + stableID + "_" + childRolloutID + ".jsonl"
	childPath := filepath.Join(home, filepath.FromSlash(childLogical))
	writeTestFile(t, childPath, childData)
	return sessions.Session{
		Agent: codex.CodexAgent, ID: stableID, Key: sessions.Key(codex.CodexAgent, stableID),
		Home: home, File: childPath, CWD: testCWD,
	}
}

func TestAttachmentV2CodexHistoryCutUsesPatchedByteLength(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	imageBytes := []byte("\x89PNG-chain-image")
	imagePath := writeAttachment(t, root, "chain.png", imageBytes)
	session := writeSmallCodexChain(t, home, imagePath)

	engine := newAttachmentEngine(t, []string{root}, nil)
	cas := newFakeCAS(t)
	result, err := engine.Export(context.Background(), session, cas.upload)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Manifest.Attachments) != 1 || len(result.Manifest.References) != 1 {
		t.Fatalf("attachments = %+v refs = %+v", result.Manifest.Attachments, result.Manifest.References)
	}
	if result.Manifest.References[0].Record != 1 {
		t.Fatalf("reference record = %d", result.Manifest.References[0].Record)
	}
	staged, err := engine.Stage(context.Background(), result.Manifest, t.TempDir(), cas.fetch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(staged.Root) })
	target := targetFor(t, t.TempDir())
	target.AgentVersion = "0.166.0"
	plan, err := engine.PlanRestore(result.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.ApplyRestore(context.Background(), plan); err != nil {
		t.Fatal(err)
	}

	pkg, err := codex.DecodeCodexPackage(result.Manifest.AgentData)
	if err != nil || len(pkg.Nodes) != 2 {
		t.Fatalf("codex package = %+v, %v", pkg, err)
	}
	parentDst := attachmentPlanFile(t, plan, pkg.Nodes[0].Path).Dst
	mainDst := plan.Files[len(plan.Files)-1].Dst
	parentRestored := readTestFile(t, parentDst)
	attachmentFile := attachmentPlanFile(t, plan, result.Manifest.Attachments[0].Path)
	if !strings.Contains(parentRestored, string(mustJSON(t, attachmentFile.Dst))) {
		t.Fatal("parent attachment reference was not rewritten")
	}

	// The child's history_base must address the exact byte cut of the patched
	// parent, not the old source offset.
	expectedCut := prefixOffset(t, parentRestored, pkg.Nodes[1].Base.EndOrdinal)
	originalCut := pkg.Nodes[1].Base.EndByteOffset
	meta, err := codex.ReadCodexMeta(mainDst)
	if err != nil {
		t.Fatal(err)
	}
	base, err := codex.ParseCodexBase(meta.HistoryBase)
	if err != nil || base == nil {
		t.Fatalf("restored base = %+v, %v", base, err)
	}
	if base.EndByteOffset != expectedCut {
		t.Fatalf("history_base.end_byte_offset = %d, want exact restored cut %d", base.EndByteOffset, expectedCut)
	}
	if base.EndByteOffset == originalCut {
		t.Fatal("target paths did not change the byte cut")
	}
	if base.EndOrdinal != pkg.Nodes[1].Base.EndOrdinal {
		t.Fatalf("end ordinal changed: %d", base.EndOrdinal)
	}
	if !strings.HasPrefix(attachmentFile.Dst, filepath.Join(target.Home, "sessions")+string(filepath.Separator)) {
		t.Fatalf("attachment not under target root: %s", attachmentFile.Dst)
	}
	if readTestFile(t, attachmentFile.Dst) != string(imageBytes) {
		t.Fatal("attachment bytes differ")
	}
}

func TestAttachmentV2CodexUnknownInputImageFailsClosed(t *testing.T) {
	root := t.TempDir()
	session, _ := codexFixture(t)
	attachAuditAppend(t, session.File, `{"type":"response_item","payload":{"type":"message","content":[{"type":"input_image","image_url":"C:\\Users\\用户\\a.png"}]}}`)
	cas := newFakeCAS(t)
	_, err := newAttachmentEngine(t, []string{root}, nil).Export(context.Background(), session, cas.upload)
	if !errors.Is(err, codex.ErrCodexDependency) || !errors.Is(err, agentstate.ErrAttachmentUnsupported) {
		t.Fatalf("error = %v", err)
	}
	if len(cas.uploads) != 0 {
		t.Fatalf("blocked export uploaded %v", cas.uploads)
	}
}

func TestAttachmentV2CodexInlineDataURLStaysV1(t *testing.T) {
	root := t.TempDir()
	session, _ := codexFixture(t)
	attachAuditAppend(t, session.File, `{"type":"response_item","payload":{"type":"message","content":[{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgo="},{"type":"input_text","text":"open /home/用户/a.png"}]}}`)
	cas := newFakeCAS(t)
	result, err := newAttachmentEngine(t, []string{root}, nil).Export(context.Background(), session, cas.upload)
	if err != nil {
		t.Fatalf("inline data URL blocked: %v", err)
	}
	if result.Manifest.Format != agentstate.ManifestFormat {
		t.Fatalf("format = %s", result.Manifest.Format)
	}
}
