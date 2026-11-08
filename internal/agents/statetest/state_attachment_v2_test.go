package statetest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	claude "agentrepo/internal/agents/claude"
	codex "agentrepo/internal/agents/codex"
	agentstate "agentrepo/internal/agentstate"
	"agentrepo/internal/sessions"
)

func newAttachmentEngine(t *testing.T, roots []string, tweak func(*agentstate.AttachmentPolicy)) *agentstate.Engine {
	t.Helper()
	policy := agentstate.AttachmentPolicy{AllowedRoots: roots}
	if tweak != nil {
		tweak(&policy)
	}
	engine, err := agentstate.NewWithAttachmentPolicy(policy, claude.State{}, codex.State{}, testAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	return engine
}

func writeAttachment(t *testing.T, root string, rel string, data []byte) string {
	t.Helper()
	path := filepath.Join(root, rel)
	writeTestFile(t, path, string(data))
	return path
}

func appendClaudeContent(t *testing.T, mainPath string, content []any) {
	t.Helper()
	line, err := json.Marshal(map[string]any{
		"type":      "user",
		"sessionId": testSessionID,
		"cwd":       testCWD,
		"version":   "2.1.316",
		"message":   map[string]any{"role": "user", "content": content},
	})
	if err != nil {
		t.Fatal(err)
	}
	attachAuditAppend(t, mainPath, string(line))
}

func attachmentPlanFile(t *testing.T, plan agentstate.Plan, logical string) agentstate.PlannedFile {
	t.Helper()
	for _, file := range plan.Files {
		if file.Logical == logical {
			return file
		}
	}
	t.Fatalf("plan has no file %s: %+v", logical, plan.Files)
	return agentstate.PlannedFile{}
}

// claudeRestoredSourcePaths returns source.path values from the given 0-based
// record of a restored Claude transcript.
func claudeRestoredSourcePaths(t *testing.T, path string, record int) []string {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(readTestFile(t, path), "\n"), "\n")
	if record >= len(lines) {
		t.Fatalf("record %d missing in %d lines", record, len(lines))
	}
	var decoded struct {
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(lines[record]), &decoded); err != nil {
		t.Fatal(err)
	}
	var content []struct {
		Type   string `json:"type"`
		Source struct {
			Type string `json:"type"`
			Path string `json:"path"`
		} `json:"source"`
	}
	if err := json.Unmarshal(decoded.Message.Content, &content); err != nil {
		// Message content can be a plain string; that carries no attachment.
		return nil
	}
	var out []string
	for _, item := range content {
		if item.Type == "image" || item.Type == "audio" {
			out = append(out, item.Source.Path)
		}
	}
	return out
}

func TestAttachmentV2ClaudeExportRestoreRewritesDeclaredPaths(t *testing.T) {
	root := t.TempDir()
	imageBytes := []byte("\x89PNG\r\n\x1a\nfake-image-bytes")
	audioBytes := []byte("RIFFfake-audio-bytes")
	imagePath := writeAttachment(t, root, filepath.Join("图片 目录", "截图 1.png"), imageBytes)
	audioPath := writeAttachment(t, root, filepath.Join("录音", "会议 2.wav"), audioBytes)

	fixture := newClaudeFixture(t)
	appendClaudeContent(t, fixture.mainPath, []any{
		map[string]any{"type": "image", "source": map[string]any{"type": "file", "path": imagePath}},
		map[string]any{"type": "audio", "source": map[string]any{"type": "file", "path": audioPath}},
	})
	engine := newAttachmentEngine(t, []string{root}, nil)

	mainDigest, err := agentstate.HashFile(fixture.mainPath)
	if err != nil {
		t.Fatal(err)
	}
	sourceBefore := fileSnapshot(t, root)
	homeBefore := fileSnapshot(t, fixture.home)

	cas := newFakeCAS(t)
	result, err := engine.Export(context.Background(), fixture.session, cas.upload)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(sourceBefore, fileSnapshot(t, root)) || !reflect.DeepEqual(homeBefore, fileSnapshot(t, fixture.home)) {
		t.Fatal("export modified a source file")
	}
	manifest := result.Manifest
	if manifest.Format != agentstate.ManifestFormatV2 {
		t.Fatalf("format = %s", manifest.Format)
	}
	if len(manifest.Attachments) != 2 || len(manifest.References) != 2 {
		t.Fatalf("attachments = %+v refs = %+v", manifest.Attachments, manifest.References)
	}
	if cas.uploads[len(cas.uploads)-1] != agentstate.KindManifest {
		t.Fatalf("manifest was not uploaded last: %v", cas.uploads)
	}
	attachmentUploads := 0
	for _, kind := range cas.uploads {
		if kind == agentstate.KindAttachment {
			attachmentUploads++
		}
	}
	if attachmentUploads != 2 {
		t.Fatalf("attachment uploads = %d (%v)", attachmentUploads, cas.uploads)
	}
	var mainFile agentstate.File
	for _, file := range manifest.Files {
		if file.Kind == agentstate.KindTranscript {
			mainFile = file
		}
	}
	if mainFile.SHA256 != mainDigest {
		t.Fatalf("source transcript was rewritten before upload")
	}
	for _, ref := range manifest.References {
		if ref.Record != 2 || !strings.Contains(ref.Transcript, testSessionID+".jsonl") {
			t.Fatalf("reference = %+v", ref)
		}
	}

	staged, err := engine.Stage(context.Background(), manifest, t.TempDir(), cas.fetch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(staged.Root) })
	cwd := t.TempDir()
	target := targetFor(t, cwd)
	plan, err := engine.PlanRestore(manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Files[0].Kind != agentstate.KindAttachment || plan.Files[1].Kind != agentstate.KindAttachment {
		t.Fatalf("attachments must be applied first: %+v", plan.Files)
	}
	if plan.Files[len(plan.Files)-1].Kind != agentstate.KindTranscript {
		t.Fatalf("main transcript must be last: %+v", plan.Files)
	}
	targetRoot := filepath.Join(target.Home, "projects", claude.EncodeProjectDir(plan.Target.CWD))
	targetByAttachment := map[string]string{}
	for _, attachment := range manifest.Attachments {
		file := attachmentPlanFile(t, plan, attachment.Path)
		want := filepath.Join(targetRoot, filepath.FromSlash(attachment.Path))
		if file.Dst != want {
			t.Fatalf("attachment %s dst = %s, want %s", attachment.Path, file.Dst, want)
		}
		if !strings.HasPrefix(file.Dst, targetRoot+string(filepath.Separator)) {
			t.Fatalf("attachment outside target root: %s", file.Dst)
		}
		targetByAttachment[attachment.Path] = file.Dst
	}
	if plan.Files[len(plan.Files)-1].TargetSHA == plan.Files[len(plan.Files)-1].SourceSHA {
		t.Fatal("main transcript rewrite did not change bytes")
	}

	if err := engine.ApplyRestore(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	mainDst := plan.Files[len(plan.Files)-1].Dst
	gotPaths := claudeRestoredSourcePaths(t, mainDst, 2)
	if len(gotPaths) != 2 {
		t.Fatalf("restored paths = %v", gotPaths)
	}
	expected := []string{}
	for _, ref := range manifest.References {
		if ref.Value == imagePath || ref.Value == audioPath {
			expected = append(expected, targetByAttachment[ref.Attachment])
		}
	}
	if !reflect.DeepEqual(gotPaths, expected) {
		t.Fatalf("restored paths = %v, want %v", gotPaths, expected)
	}
	for _, attachment := range manifest.Attachments {
		file := attachmentPlanFile(t, plan, attachment.Path)
		data := readTestFile(t, file.Dst)
		switch attachment.MIME {
		case "image/png":
			if data != string(imageBytes) {
				t.Fatalf("image bytes differ: %q", data)
			}
		case "audio/wav":
			if data != string(audioBytes) {
				t.Fatalf("audio bytes differ: %q", data)
			}
		}
	}
	// The cwd relocation still applies to every record.
	if cwd := claudeRecordCWD(t, mainDst, 0); cwd != plan.Target.CWD {
		t.Fatalf("restored cwd = %q, want %q", cwd, plan.Target.CWD)
	}

	afterApply := fileSnapshot(t, target.Home)
	replanned, err := engine.PlanRestore(manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range replanned.Files {
		if !file.Skip {
			t.Fatalf("%s should be skipped after apply", file.Logical)
		}
	}
	if err := engine.ApplyRestore(context.Background(), replanned); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(afterApply, fileSnapshot(t, target.Home)) {
		t.Fatal("second apply changed target files")
	}
}

func claudeRecordCWD(t *testing.T, path string, record int) string {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(readTestFile(t, path), "\n"), "\n")
	var decoded struct {
		CWD string `json:"cwd"`
	}
	if err := json.Unmarshal([]byte(lines[record]), &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded.CWD
}

func TestAttachmentV2UnknownReferenceBlocksBeforeUpload(t *testing.T) {
	cases := []struct {
		name   string
		engine func(*testing.T) (*agentstate.Engine, sessions.Session, string)
		want   error
	}{
		{
			name: "claude document",
			engine: func(t *testing.T) (*agentstate.Engine, sessions.Session, string) {
				root := t.TempDir()
				path := writeAttachment(t, root, "a.pdf", []byte("pdf"))
				fixture := newClaudeFixture(t)
				appendClaudeContent(t, fixture.mainPath, []any{
					map[string]any{"type": "document", "source": map[string]any{"type": "file", "path": path}},
				})
				return newAttachmentEngine(t, []string{root}, nil), fixture.session, ""
			},
			want: claude.ErrClaudeDependency,
		},
		{
			name: "claude unknown source",
			engine: func(t *testing.T) (*agentstate.Engine, sessions.Session, string) {
				root := t.TempDir()
				fixture := newClaudeFixture(t)
				appendClaudeContent(t, fixture.mainPath, []any{
					map[string]any{"type": "image", "source": map[string]any{"type": "s3", "url": "s3://bucket/a"}},
				})
				return newAttachmentEngine(t, []string{root}, nil), fixture.session, ""
			},
			want: claude.ErrClaudeDependency,
		},
		{
			name: "codex input_image file url",
			engine: func(t *testing.T) (*agentstate.Engine, sessions.Session, string) {
				root := t.TempDir()
				session, _ := codexFixture(t)
				attachAuditAppend(t, session.File, `{"type":"response_item","payload":{"type":"message","content":[{"type":"input_image","image_url":"file:///C:/a.png"}]}}`)
				return newAttachmentEngine(t, []string{root}, nil), session, ""
			},
			want: codex.ErrCodexDependency,
		},
		{
			name: "codex local_image without path",
			engine: func(t *testing.T) (*agentstate.Engine, sessions.Session, string) {
				root := t.TempDir()
				session, _ := codexFixture(t)
				attachAuditAppend(t, session.File, `{"type":"response_item","payload":{"type":"message","content":[{"type":"local_image"}]}}`)
				return newAttachmentEngine(t, []string{root}, nil), session, ""
			},
			want: codex.ErrCodexDependency,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			engine, session, _ := tc.engine(t)
			cas := newFakeCAS(t)
			_, err := engine.Export(context.Background(), session, cas.upload)
			if !errors.Is(err, tc.want) || !errors.Is(err, agentstate.ErrAttachmentUnsupported) {
				t.Fatalf("error = %v, want %v and ErrAttachmentUnsupported", err, tc.want)
			}
			if len(cas.uploads) != 0 {
				t.Fatalf("blocked export uploaded %v", cas.uploads)
			}
		})
	}
}

func TestAttachmentV2MissingAndChangedSourcesBlock(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		root := t.TempDir()
		fixture := newClaudeFixture(t)
		appendClaudeContent(t, fixture.mainPath, []any{
			map[string]any{"type": "image", "source": map[string]any{"type": "file", "path": filepath.Join(root, "absent.png")}},
		})
		cas := newFakeCAS(t)
		_, err := newAttachmentEngine(t, []string{root}, nil).Export(context.Background(), fixture.session, cas.upload)
		if !errors.Is(err, agentstate.ErrAttachmentMissing) {
			t.Fatalf("error = %v", err)
		}
		if len(cas.uploads) != 0 {
			t.Fatalf("missing attachment uploaded %v", cas.uploads)
		}
	})

	t.Run("changed during export", func(t *testing.T) {
		root := t.TempDir()
		path := writeAttachment(t, root, "a.png", []byte("image"))
		fixture := newClaudeFixture(t)
		appendClaudeContent(t, fixture.mainPath, []any{
			map[string]any{"type": "image", "source": map[string]any{"type": "file", "path": path}},
		})
		cas := newFakeCAS(t)
		upload := func(ctx context.Context, src, kind string) (string, error) {
			if kind == agentstate.KindTranscript {
				file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
				if err == nil {
					_, _ = file.WriteString("mutation")
					_ = file.Close()
				}
			}
			return cas.upload(ctx, src, kind)
		}
		_, err := newAttachmentEngine(t, []string{root}, nil).Export(context.Background(), fixture.session, upload)
		if !errors.Is(err, agentstate.ErrAttachmentChanged) {
			t.Fatalf("error = %v", err)
		}
		for _, kind := range cas.uploads {
			if kind == agentstate.KindManifest {
				t.Fatal("mixed snapshot manifest published")
			}
		}
	})
}

func TestAttachmentV2TamperedObjectAndApplyRollback(t *testing.T) {
	root := t.TempDir()
	path := writeAttachment(t, root, "a.png", []byte("image-bytes"))
	fixture := newClaudeFixture(t)
	appendClaudeContent(t, fixture.mainPath, []any{
		map[string]any{"type": "image", "source": map[string]any{"type": "file", "path": path}},
	})
	engine := newAttachmentEngine(t, []string{root}, nil)
	cas := newFakeCAS(t)
	result, err := engine.Export(context.Background(), fixture.session, cas.upload)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := engine.Stage(context.Background(), result.Manifest, t.TempDir(), cas.fetch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(staged.Root) })
	target := targetFor(t, t.TempDir())
	plan, err := engine.PlanRestore(result.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	attachmentPath := result.Manifest.Attachments[0].Path
	tamperedBytes := append([]byte(nil), []byte("image-bytes")...)
	tamperedBytes[0] = 'X'
	if err := os.WriteFile(staged.Files[attachmentPath], tamperedBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.PlanRestore(result.Manifest, staged, target); !errors.Is(err, agentstate.ErrDigestMismatch) {
		t.Fatalf("tampered attachment error = %v", err)
	}

	// Restore the object and plan again, then break the main transcript so the
	// apply fails after the attachment dependency was written.
	local, err := engine.Stage(context.Background(), result.Manifest, t.TempDir(), cas.fetch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(local.Root) })
	plan, err = engine.PlanRestore(result.Manifest, local, target)
	if err != nil {
		t.Fatal(err)
	}
	main := plan.Files[len(plan.Files)-1]
	// A valid extra record keeps the rewrite pass runnable but changes the
	// staged source bytes, so the apply must fail on the source digest.
	tampered := readTestFile(t, main.Source) + `{"cwd":` + string(mustJSON(t, plan.Manifest.SourceCWD)) + `}` + "\n"
	if err := os.WriteFile(main.Source, []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := engine.ApplyRestore(context.Background(), plan); !errors.Is(err, agentstate.ErrPlanChanged) {
		t.Fatalf("apply error = %v", err)
	}
	if _, err := os.Stat(main.Dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("main transcript was published after a dependency failure")
	}
	attachmentDst := attachmentPlanFile(t, plan, attachmentPath).Dst
	if _, err := os.Stat(attachmentDst); err != nil {
		t.Fatalf("attachment dependency should be written first: %v", err)
	}
}

func TestAttachmentV2QuotasAndPolicyBlockBeforeUpload(t *testing.T) {
	root := t.TempDir()
	image := writeAttachment(t, root, "a.png", []byte("1234567890"))
	other := writeAttachment(t, root, "b.png", []byte("abcdefghij"))

	cases := []struct {
		name   string
		policy func(*agentstate.AttachmentPolicy)
		setup  func(*testing.T, *claudeFixture)
		want   error
	}{
		{
			name:   "count",
			policy: func(p *agentstate.AttachmentPolicy) { p.MaxCount = 1 },
			setup: func(t *testing.T, fixture *claudeFixture) {
				appendClaudeContent(t, fixture.mainPath, []any{
					map[string]any{"type": "image", "source": map[string]any{"type": "file", "path": image}},
					map[string]any{"type": "image", "source": map[string]any{"type": "file", "path": other}},
				})
			},
			want: agentstate.ErrAttachmentPolicy,
		},
		{
			name:   "file bytes",
			policy: func(p *agentstate.AttachmentPolicy) { p.MaxFileBytes = 4 },
			setup: func(t *testing.T, fixture *claudeFixture) {
				appendClaudeContent(t, fixture.mainPath, []any{
					map[string]any{"type": "image", "source": map[string]any{"type": "file", "path": image}},
				})
			},
			want: agentstate.ErrAttachmentTooLarge,
		},
		{
			name:   "total bytes",
			policy: func(p *agentstate.AttachmentPolicy) { p.MaxTotalBytes = 12; p.MaxFileBytes = 12 },
			setup: func(t *testing.T, fixture *claudeFixture) {
				appendClaudeContent(t, fixture.mainPath, []any{
					map[string]any{"type": "image", "source": map[string]any{"type": "file", "path": image}},
					map[string]any{"type": "image", "source": map[string]any{"type": "file", "path": other}},
				})
			},
			want: agentstate.ErrAttachmentTooLarge,
		},
		{
			name:   "depth",
			policy: func(p *agentstate.AttachmentPolicy) { p.MaxDepth = 1 },
			setup: func(t *testing.T, fixture *claudeFixture) {
				deep := writeAttachment(t, root, filepath.Join("one", "two", "c.png"), []byte("x"))
				appendClaudeContent(t, fixture.mainPath, []any{
					map[string]any{"type": "image", "source": map[string]any{"type": "file", "path": deep}},
				})
			},
			want: agentstate.ErrAttachmentPolicy,
		},
		{
			name:   "outside roots",
			policy: nil,
			setup: func(t *testing.T, fixture *claudeFixture) {
				outside := writeAttachment(t, t.TempDir(), "d.png", []byte("x"))
				appendClaudeContent(t, fixture.mainPath, []any{
					map[string]any{"type": "image", "source": map[string]any{"type": "file", "path": outside}},
				})
			},
			want: agentstate.ErrAttachmentPolicy,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newClaudeFixture(t)
			tc.setup(t, fixture)
			engine := newAttachmentEngine(t, []string{root}, tc.policy)
			cas := newFakeCAS(t)
			_, err := engine.Export(context.Background(), fixture.session, cas.upload)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
			if len(cas.uploads) != 0 {
				t.Fatalf("blocked export uploaded %v", cas.uploads)
			}
		})
	}
}

func TestAttachmentV2CredentialAndProseClassification(t *testing.T) {
	root := t.TempDir()
	credentials := writeAttachment(t, root, filepath.Join(".ssh", "id_rsa"), []byte("private"))
	fixture := newClaudeFixture(t)
	appendClaudeContent(t, fixture.mainPath, []any{
		map[string]any{"type": "image", "source": map[string]any{"type": "file", "path": credentials}},
	})
	cas := newFakeCAS(t)
	_, err := newAttachmentEngine(t, []string{root}, nil).Export(context.Background(), fixture.session, cas.upload)
	if !errors.Is(err, agentstate.ErrAttachmentPolicy) {
		t.Fatalf("credential error = %v", err)
	}
	if len(cas.uploads) != 0 {
		t.Fatalf("credential path uploaded %v", cas.uploads)
	}

	clean := newClaudeFixture(t)
	appendClaudeContent(t, clean.mainPath, []any{
		map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "iVBORw0KGgo="}},
		map[string]any{"type": "text", "text": "open E:\\图片\\a.png and /home/用户/a.png"},
	})
	cleanCAS := newFakeCAS(t)
	result, err := newAttachmentEngine(t, []string{root}, nil).Export(context.Background(), clean.session, cleanCAS.upload)
	if err != nil {
		t.Fatalf("prose or inline data blocked: %v", err)
	}
	if result.Manifest.Format != agentstate.ManifestFormat || len(result.Manifest.Attachments) != 0 {
		t.Fatalf("prose produced an attachment closure: %+v", result.Manifest)
	}
}

func TestAttachmentV2DuplicateContentSharesObject(t *testing.T) {
	root := t.TempDir()
	first := writeAttachment(t, root, "one.png", []byte("same-bytes"))
	second := writeAttachment(t, root, "two.png", []byte("same-bytes"))
	fixture := newClaudeFixture(t)
	appendClaudeContent(t, fixture.mainPath, []any{
		map[string]any{"type": "image", "source": map[string]any{"type": "file", "path": first}},
		map[string]any{"type": "image", "source": map[string]any{"type": "file", "path": second}},
	})
	engine := newAttachmentEngine(t, []string{root}, nil)
	cas := newFakeCAS(t)
	result, err := engine.Export(context.Background(), fixture.session, cas.upload)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Manifest.Attachments) != 1 || len(result.Manifest.References) != 2 {
		t.Fatalf("attachments = %+v refs = %+v", result.Manifest.Attachments, result.Manifest.References)
	}
	object := result.Manifest.Attachments[0]
	if len(result.Manifest.References[0].Attachment) == 0 || result.Manifest.References[0].Attachment != object.Path || result.Manifest.References[1].Attachment != object.Path {
		t.Fatalf("references do not share the declared object: %+v", result.Manifest.References)
	}
	sum := sha256.Sum256([]byte("same-bytes"))
	if object.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("object digest = %s", object.SHA256)
	}
}

func TestAttachmentV2ManifestFeatureGates(t *testing.T) {
	root := t.TempDir()
	path := writeAttachment(t, root, "a.png", []byte("image"))
	fixture := newClaudeFixture(t)
	appendClaudeContent(t, fixture.mainPath, []any{
		map[string]any{"type": "image", "source": map[string]any{"type": "file", "path": path}},
	})
	engine := newAttachmentEngine(t, []string{root}, nil)
	cas := newFakeCAS(t)
	result, err := engine.Export(context.Background(), fixture.session, cas.upload)
	if err != nil {
		t.Fatal(err)
	}
	if result.Manifest.Format != agentstate.ManifestFormatV2 {
		t.Fatal("expected v2 manifest")
	}

	v1 := agentstate.New(claude.State{}, codex.State{}, testAdapter{})
	if _, err := v1.ReadManifest(result.ManifestJSON); !errors.Is(err, agentstate.ErrUnsupportedManifestFormat) {
		t.Fatalf("v1 reader error = %v", err)
	}
	if err := v1.ValidateManifest(result.Manifest); !errors.Is(err, agentstate.ErrUnsupportedManifestFormat) {
		t.Fatalf("v1 validate error = %v", err)
	}
	if _, err := v1.Stage(context.Background(), result.Manifest, t.TempDir(), cas.fetch); !errors.Is(err, agentstate.ErrUnsupportedManifestFormat) {
		t.Fatalf("v1 stage error = %v", err)
	}

	// A capable reader rejects a v2 manifest with an unknown field instead of
	// silently ignoring it.
	var raw map[string]any
	if err := json.Unmarshal(result.ManifestJSON, &raw); err != nil {
		t.Fatal(err)
	}
	raw["futureAttachmentField"] = true
	unknown, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.ReadManifest(unknown); !errors.Is(err, agentstate.ErrInvalidManifest) {
		t.Fatalf("unknown v2 field error = %v", err)
	}

	// A future format version is explicitly unsupported, never ignored.
	future := strings.Replace(string(result.ManifestJSON), agentstate.ManifestFormatV2, "agentrepo.native-state/3", 1)
	if _, err := engine.ReadManifest([]byte(future)); !errors.Is(err, agentstate.ErrUnsupportedManifestFormat) {
		t.Fatalf("future format error = %v", err)
	}
}

func TestMarshalManifestV1BytesUnchanged(t *testing.T) {
	manifest := validManifest()
	got, err := testStateEngine().MarshalManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	dir := claude.EncodeProjectDir(testCWD)
	id := testSessionID
	want := `{
  "format": "agentrepo.native-state/1",
  "agent": "claude",
  "cliVersion": "2.1.316",
  "nativeSessionId": "` + id + `",
  "sessionKey": "` + sessions.Key(claude.Agent, id) + `",
  "sourceOs": "windows",
  "sourceCwd": "E:\\project\\AgentRepo",
  "sourceProjectDir": "` + dir + `",
  "files": [
    {
      "path": "projects/` + dir + `/` + id + `.jsonl",
      "kind": "transcript",
      "sha256": "` + strings.Repeat("a", 64) + `"
    },
    {
      "path": "projects/` + dir + `/` + id + `/subagents/agent-1.jsonl",
      "kind": "subagent-transcript",
      "sha256": "` + strings.Repeat("b", 64) + `"
    }
  ],
  "createdAt": "1970-01-01T00:00:00Z"
}
`
	if string(got) != want {
		t.Fatalf("v1 manifest bytes changed:\n got %s\nwant %s", got, want)
	}
	if bytes.Contains(got, []byte("attachments")) || bytes.Contains(got, []byte("references")) {
		t.Fatal("v1 manifest leaks v2 fields")
	}
}

// TestAttachmentV2ClaudeSubagentTranscriptIsDeclaredPerFile proves a
// subagent transcript declares its own references and is rewritten
// independently from the main record.
func TestAttachmentV2ClaudeSubagentTranscriptIsDeclaredPerFile(t *testing.T) {
	root := t.TempDir()
	path := writeAttachment(t, root, "subagent.png", []byte("image"))
	fixture := newClaudeFixture(t)
	subagent := filepath.Join(fixture.sessionDir, "subagents", "agent-abc.jsonl")
	line, err := json.Marshal(map[string]any{
		"type":      "user",
		"sessionId": testSessionID,
		"cwd":       testCWD,
		"version":   "2.1.316",
		"message": map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "image", "source": map[string]any{"type": "file", "path": path}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	attachAuditAppend(t, subagent, string(line))

	engine := newAttachmentEngine(t, []string{root}, nil)
	cas := newFakeCAS(t)
	result, err := engine.Export(context.Background(), fixture.session, cas.upload)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Manifest.References) != 1 || !strings.Contains(result.Manifest.References[0].Transcript, "subagents/agent-abc.jsonl") {
		t.Fatalf("references = %+v", result.Manifest.References)
	}
	staged, err := engine.Stage(context.Background(), result.Manifest, t.TempDir(), cas.fetch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(staged.Root) })
	target := targetFor(t, t.TempDir())
	plan, err := engine.PlanRestore(result.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.ApplyRestore(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	subagentPlan := attachmentPlanFile(t, plan, result.Manifest.References[0].Transcript)
	attachmentDst := attachmentPlanFile(t, plan, result.Manifest.Attachments[0].Path).Dst
	if got := claudeRestoredSourcePaths(t, subagentPlan.Dst, 1); len(got) != 1 || got[0] != attachmentDst {
		t.Fatalf("subagent restored paths = %v, want %s", got, attachmentDst)
	}
	mainDst := plan.Files[len(plan.Files)-1].Dst
	if got := claudeRestoredSourcePaths(t, mainDst, 0); len(got) != 0 {
		t.Fatalf("main transcript gained a reference: %v", got)
	}
}

func TestAttachmentPolicySnapshotFromEngine(t *testing.T) {
	root := t.TempDir()
	engine := newAttachmentEngine(t, []string{root}, func(p *agentstate.AttachmentPolicy) { p.MaxCount = 3 })
	if !engine.AttachmentsEnabled() {
		t.Fatal("engine not enabled")
	}
	snapshot := engine.AttachmentPolicySnapshot()
	if snapshot.Disabled || snapshot.MaxCount != 3 || len(snapshot.AllowedRoots) != 1 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	if agentstate.New(claude.State{}).AttachmentsEnabled() {
		t.Fatal("v1 engine reports attachment capability")
	}
	// The engine has no implicit home root.
	home, err := os.UserHomeDir()
	if err == nil && len(home) > 0 && len(snapshot.AllowedRoots) == 1 {
		if strings.EqualFold(filepath.Clean(snapshot.AllowedRoots[0]), filepath.Clean(home)) {
			t.Fatal("policy implicitly used the user home")
		}
	}
}

// TestAttachmentV2ExportUsesSnapshotNotSourceBytes proves the upload carries the
// snapshot even if the source file is replaced after capture.
func TestAttachmentV2ExportUsesSnapshotNotSourceBytes(t *testing.T) {
	root := t.TempDir()
	original := []byte("original-image")
	path := writeAttachment(t, root, "a.png", original)
	fixture := newClaudeFixture(t)
	appendClaudeContent(t, fixture.mainPath, []any{
		map[string]any{"type": "image", "source": map[string]any{"type": "file", "path": path}},
	})
	cas := newFakeCAS(t)
	hijacked := false
	upload := func(ctx context.Context, src, kind string) (string, error) {
		if kind == agentstate.KindAttachment && !hijacked {
			hijacked = true
			// Replace the source after the snapshot; the upload must still be
			// the captured bytes and the final recheck must fail the export.
			if err := os.WriteFile(path, []byte("replaced-image"), 0o644); err != nil {
				t.Fatal(err)
			}
			now := time.Now().Add(2 * time.Second)
			_ = os.Chtimes(path, now, now)
		}
		return cas.upload(ctx, src, kind)
	}
	_, err := newAttachmentEngine(t, []string{root}, nil).Export(context.Background(), fixture.session, upload)
	if !errors.Is(err, agentstate.ErrAttachmentChanged) {
		t.Fatalf("error = %v", err)
	}
	for _, kind := range cas.uploads {
		if kind == agentstate.KindManifest {
			t.Fatal("manifest published for a mixed snapshot")
		}
	}
}

func TestAttachmentReadOnlyPolicyAndExportDenial(t *testing.T) {
	readOnly, err := agentstate.NewWithAttachmentPolicy(agentstate.AttachmentPolicy{ReadOnly: true}, claude.State{}, codex.State{})
	if err != nil {
		t.Fatal(err)
	}
	if !readOnly.AttachmentsEnabled() || !readOnly.AttachmentsReadOnly() {
		t.Fatalf("read-only engine capability = %v/%v", readOnly.AttachmentsEnabled(), readOnly.AttachmentsReadOnly())
	}
	snapshot := readOnly.AttachmentPolicySnapshot()
	if !snapshot.ReadOnly || snapshot.Disabled || len(snapshot.AllowedRoots) != 0 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	// A normal engine still needs explicit roots; read-only is the only mode
	// where the root list may be empty.
	if _, err := agentstate.NewWithAttachmentPolicy(agentstate.AttachmentPolicy{}, claude.State{}); !errors.Is(err, agentstate.ErrAttachmentPolicy) {
		t.Fatalf("rootless export engine error = %v", err)
	}
	if _, err := agentstate.NewWithAttachmentPolicy(agentstate.AttachmentPolicy{MaxCount: 2}, claude.State{}); !errors.Is(err, agentstate.ErrAttachmentPolicy) {
		t.Fatalf("rootless export engine with limits error = %v", err)
	}
}

func TestReadOnlyEngineReadsV2ButNeverExports(t *testing.T) {
	root := t.TempDir()
	path := writeAttachment(t, root, "a.png", []byte("image-bytes"))
	fixture := newClaudeFixture(t)
	appendClaudeContent(t, fixture.mainPath, []any{
		map[string]any{"type": "image", "source": map[string]any{"type": "file", "path": path}},
	})
	exportEngine := newAttachmentEngine(t, []string{root}, nil)
	cas := newFakeCAS(t)
	result, err := exportEngine.Export(context.Background(), fixture.session, cas.upload)
	if err != nil {
		t.Fatal(err)
	}
	readOnly, err := agentstate.NewWithAttachmentPolicy(agentstate.AttachmentPolicy{ReadOnly: true}, claude.State{}, codex.State{})
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := readOnly.ReadManifest(result.ManifestJSON)
	if err != nil {
		t.Fatalf("read-only read: %v", err)
	}
	if len(manifest.Attachments) != 1 {
		t.Fatalf("manifest = %+v", manifest)
	}
	if err := readOnly.ValidateManifest(manifest); err != nil {
		t.Fatalf("read-only validate: %v", err)
	}
	staged, err := readOnly.Stage(context.Background(), manifest, t.TempDir(), cas.fetch)
	if err != nil {
		t.Fatalf("read-only stage: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(staged.Root) })
	target := targetFor(t, t.TempDir())
	plan, err := readOnly.PlanRestore(manifest, staged, target)
	if err != nil {
		t.Fatalf("read-only plan: %v", err)
	}
	if err := readOnly.ApplyRestore(context.Background(), plan); err != nil {
		t.Fatalf("read-only apply: %v", err)
	}
	if _, err := os.Stat(plan.Files[len(plan.Files)-1].Dst); err != nil {
		t.Fatalf("restored main transcript missing: %v", err)
	}

	// Export must fail before Layout/Collect ever touches the source: the
	// session below points at a nonexistent home, yet only the read-only error
	// is returned and the upload callback is never called.
	called := false
	upload := func(context.Context, string, string) (string, error) {
		called = true
		return "", errors.New("must not be called")
	}
	missing := sessions.Session{
		Key:   sessions.Key(claude.Agent, testSessionID),
		ID:    testSessionID,
		Agent: claude.Agent,
		Home:  filepath.Join(t.TempDir(), "missing-home"),
		File:  filepath.Join(t.TempDir(), "missing-home", "x.jsonl"),
	}
	_, err = readOnly.Export(context.Background(), missing, upload)
	if !errors.Is(err, agentstate.ErrAttachmentReadOnly) {
		t.Fatalf("read-only export error = %v", err)
	}
	if called {
		t.Fatal("read-only export called the upload function")
	}
}

// TestAttachmentV2CollisionIsRejectedBeforeWriting proves an attachment
// destination that already holds different bytes blocks the plan and leaves
// the target untouched.
func TestAttachmentV2CollisionIsRejectedBeforeWriting(t *testing.T) {
	root := t.TempDir()
	path := writeAttachment(t, root, "a.png", []byte("image-bytes"))
	fixture := newClaudeFixture(t)
	appendClaudeContent(t, fixture.mainPath, []any{
		map[string]any{"type": "image", "source": map[string]any{"type": "file", "path": path}},
	})
	engine := newAttachmentEngine(t, []string{root}, nil)
	cas := newFakeCAS(t)
	result, err := engine.Export(context.Background(), fixture.session, cas.upload)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := engine.Stage(context.Background(), result.Manifest, t.TempDir(), cas.fetch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(staged.Root) })
	target := targetFor(t, t.TempDir())
	plan, err := engine.PlanRestore(result.Manifest, staged, target)
	if err != nil {
		t.Fatal(err)
	}
	attachmentDst := attachmentPlanFile(t, plan, result.Manifest.Attachments[0].Path).Dst
	writeTestFile(t, attachmentDst, "other bytes")
	if _, err := engine.PlanRestore(result.Manifest, staged, target); !errors.Is(err, agentstate.ErrTargetCollision) {
		t.Fatalf("collision error = %v", err)
	}
	main := plan.Files[len(plan.Files)-1]
	if _, err := os.Stat(main.Dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("blocked plan left a main transcript")
	}
}

// TestAttachmentV2CapabilityNeverRelaxesV1Manifest proves an old v1 manifest
// whose transcript still carries a local reference stays blocked: capability is
// an explicit declaration, not a blanket permission.
func TestAttachmentV2CapabilityNeverRelaxesV1Manifest(t *testing.T) {
	root := t.TempDir()
	path := writeAttachment(t, root, "a.png", []byte("image"))
	fixture := newClaudeFixture(t)
	appendClaudeContent(t, fixture.mainPath, []any{
		map[string]any{"type": "image", "source": map[string]any{"type": "file", "path": path}},
	})
	engine := newAttachmentEngine(t, []string{root}, nil)
	cas := newFakeCAS(t)
	result, err := engine.Export(context.Background(), fixture.session, cas.upload)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := engine.Stage(context.Background(), result.Manifest, t.TempDir(), cas.fetch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(staged.Root) })

	v1 := result.Manifest
	v1.Format = agentstate.ManifestFormat
	v1.Attachments = nil
	v1.References = nil
	native := make([]agentstate.File, 0, len(v1.Files))
	for _, file := range v1.Files {
		if file.Kind != agentstate.KindAttachment {
			native = append(native, file)
		}
	}
	v1.Files = native
	if err := engine.ValidateManifest(v1); err != nil {
		t.Fatalf("downgraded v1 manifest invalid: %v", err)
	}
	target := targetFor(t, t.TempDir())
	if _, err := engine.PlanRestore(v1, staged, target); !errors.Is(err, claude.ErrClaudeDependency) {
		t.Fatalf("v1 reference was not blocked: %v", err)
	}
	before := fileSnapshot(t, target.Home)
	if len(before) != 0 {
		t.Fatalf("blocked plan wrote %v", before)
	}
}

// TestAttachmentV2TamperedDeclarationsNeverRewriteUnknownPaths proves the
// manifest is an allow-list: a changed source value or a weaker local policy
// blocks the restore instead of relocating an undeclared path.
func TestAttachmentV2TamperedDeclarationsNeverRewriteUnknownPaths(t *testing.T) {
	root := t.TempDir()
	path := writeAttachment(t, root, "a.png", []byte("image"))
	fixture := newClaudeFixture(t)
	appendClaudeContent(t, fixture.mainPath, []any{
		map[string]any{"type": "image", "source": map[string]any{"type": "file", "path": path}},
	})
	engine := newAttachmentEngine(t, []string{root}, nil)
	cas := newFakeCAS(t)
	result, err := engine.Export(context.Background(), fixture.session, cas.upload)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := engine.Stage(context.Background(), result.Manifest, t.TempDir(), cas.fetch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(staged.Root) })
	target := targetFor(t, t.TempDir())

	tampered := result.Manifest
	tampered.References = append([]agentstate.AttachmentReference(nil), result.Manifest.References...)
	tampered.References[0].Value = filepath.Join(root, "different.png")
	before := fileSnapshot(t, target.Home)
	if _, err := engine.PlanRestore(tampered, staged, target); err == nil {
		t.Fatal("a changed declared source value was accepted")
	}
	if !reflect.DeepEqual(before, fileSnapshot(t, target.Home)) {
		t.Fatal("blocked plan wrote to the target")
	}

	// A capable engine with a smaller local quota must reject the package
	// instead of restoring an unbounded closure.
	small := newAttachmentEngine(t, []string{root}, func(p *agentstate.AttachmentPolicy) { p.MaxCount = 1 })
	twoRefs := result.Manifest
	twoRefs.Attachments = append(twoRefs.Attachments, result.Manifest.Attachments[0])
	if err := small.ValidateManifest(twoRefs); !errors.Is(err, agentstate.ErrAttachmentPolicy) {
		t.Fatalf("quota validation error = %v", err)
	}

	roundTrip, err := engine.ReadManifest(result.ManifestJSON)
	if err != nil {
		t.Fatalf("capable reader rejected its own v2 manifest: %v", err)
	}
	if len(roundTrip.Attachments) != 1 || len(roundTrip.References) != 1 {
		t.Fatalf("round trip = %+v", roundTrip)
	}
}
