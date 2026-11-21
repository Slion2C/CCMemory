package agy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/sessions"
)

func TestRealAgyMockGeminiEndToEnd(t *testing.T) {
	if os.Getenv("AGENTREPO_REAL_AGY") != "1" {
		t.Skip("set AGENTREPO_REAL_AGY=1 to run real agy CLI probe tests")
	}

	var mu sync.Mutex
	var capturedBodies []string
	replyText := "MOCK_GEMINI_REPLY_1"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "models") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"models":[{"name":"models/gemini-2.5-flash","displayName":"Mock Gemini","supportedGenerationMethods":["generateContent","streamGenerateContent"]}]}`))
			return
		}
		if r.Method == http.MethodPost {
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			capturedBodies = append(capturedBodies, string(raw))
			reply := replyText
			mu.Unlock()

			resp := map[string]any{
				"candidates": []map[string]any{{
					"content":      map[string]any{"role": "model", "parts": []map[string]any{{"text": reply}}},
					"finishReason": "STOP",
					"index":        0,
				}},
				"usageMetadata": map[string]any{"promptTokenCount": 5, "candidatesTokenCount": 3, "totalTokenCount": 8},
				"modelVersion":  "gemini-mock",
				"responseId":    "mock-resp-1",
			}
			body, _ := json.Marshal(resp)
			if strings.Contains(r.URL.Path, ":streamGenerateContent") {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: " + string(body) + "\n\n"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	root, err := os.MkdirTemp("", "real-agy-e2e-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = RemoveDirWithRetry(root) }()

	homeSrc := filepath.Join(root, "home-src", ".gemini", appDataDirCLI)
	homeDst := filepath.Join(root, "home-dst", ".gemini", appDataDirCLI)
	cwdSrc := filepath.Join(root, "repo-alpha")
	cwdDst := filepath.Join(root, "repo-beta")
	for _, dir := range []string{homeSrc, homeDst, cwdSrc, cwdDst} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, h := range []string{homeSrc, homeDst} {
		if err := os.WriteFile(filepath.Join(h, "settings.json"), []byte(`{"modelProvider":"gemini"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	baseEnv := func() []string {
		return append(os.Environ(),
			"GEMINI_API_KEY=fake-test-key",
			"GOOGLE_GEMINI_BASE_URL="+srv.URL,
		)
	}
	runner := ExecRunner{Environ: baseEnv}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	// 1. Version & Models probes.
	verOut, err := runner.Version(ctx, homeSrc)
	if err != nil {
		t.Fatalf("Version failed: %v", err)
	}
	ver, ok := (State{}).ParseVersion(verOut)
	if !ok || !agentstate.VersionInRange(State{}, ver) {
		t.Fatalf("unexpected real agy version %q", verOut)
	}
	modelsOut, err := runner.Models(ctx, homeSrc)
	if err != nil {
		t.Fatalf("Models failed: %v", err)
	}
	if auth, err := (State{}).ParseAuth(modelsOut); err != nil || !auth.Ready {
		t.Fatalf("ParseAuth failed: %+v, %v", auth, err)
	}

	// 2. Create real session in cwdSrc via stream-json stdin.
	inJSON := `{"event":"user","message":{"role":"user","content":"REAL_AGY_TURN_1_ALPHA"}}` + "\n"
	outBytes, err := runner.Run(ctx, homeSrc, cwdSrc, 0, []byte(inJSON), "--input-format", "stream-json", "--output-format", "stream-json", "--mode", "plan")
	if err != nil {
		t.Fatalf("create turn failed: %v (out=%s)", err, string(outBytes))
	}
	var cid string
	for _, line := range splitNonEmptyLines(outBytes) {
		var ev struct {
			Event          string `json:"event"`
			ConversationID string `json:"conversation_id"`
		}
		if json.Unmarshal(line, &ev) == nil && ev.ConversationID != "" {
			cid = ev.ConversationID
			break
		}
	}
	if !sessions.ValidSessionID(cid) {
		t.Fatalf("failed to capture valid conversation_id from stdout: %s", string(outBytes))
	}

	// 3. Export from homeSrc & Restore to homeDst with cwdDst.
	casDir := filepath.Join(root, "cas")
	if err := os.MkdirAll(casDir, 0o700); err != nil {
		t.Fatal(err)
	}
	engine := agentstate.New(State{Runner: runner})
	res, err := engine.Export(ctx, sessions.Session{ID: cid, Agent: Agent, Home: homeSrc, CWD: cwdSrc}, func(_ context.Context, p, _ string) (string, error) {
		data, err := os.ReadFile(p)
		if err != nil {
			return "", err
		}
		sum := sha256.Sum256(data)
		digest := hex.EncodeToString(sum[:])
		return digest, os.WriteFile(filepath.Join(casDir, digest), data, 0o600)
	})
	if err != nil {
		t.Fatalf("Export failed: %v", err)
	}
	stageDir := filepath.Join(root, "stage")
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	staged, err := engine.Stage(ctx, res.Manifest, stageDir, func(_ context.Context, digest, dst string) error {
		data, err := os.ReadFile(filepath.Join(casDir, digest))
		if err != nil {
			return err
		}
		return os.WriteFile(dst, data, 0o600)
	})
	if err != nil {
		t.Fatalf("Stage failed: %v", err)
	}
	plan, err := engine.PlanRestore(res.Manifest, staged, agentstate.Target{
		Home:         homeDst,
		CWD:          cwdDst,
		OS:           runtime.GOOS,
		AgentVersion: ver.String(),
		AuthReady:    true,
	})
	if err != nil {
		t.Fatalf("PlanRestore failed: %v", err)
	}
	if err := engine.ApplyRestore(ctx, plan); err != nil {
		t.Fatalf("ApplyRestore failed: %v", err)
	}

	// 4. Materialize cold-restored session in homeDst before running turn 2.
	derivedDir := filepath.Join(root, "derived")
	if _, err := (Transcript{}).Materialize(ctx, homeDst, derivedDir); err != nil {
		t.Fatalf("Materialize(homeDst) failed: %v", err)
	}
	info, _, err := (Transcript{}).Inspect(filepath.Join(derivedDir, cid+".jsonl"), 1<<20)
	if err != nil || info.CWD != cwdDst {
		t.Fatalf("cold-restored Inspect = %+v, err=%v (want cwd=%s)", info, err, cwdDst)
	}

	// 5. Resume restored session in homeDst + cwdDst and assert turn 1 replay & zero cwdSrc leakage.
	mu.Lock()
	capturedBodies = nil
	replyText = "MOCK_GEMINI_REPLY_2"
	mu.Unlock()
	if _, err := runner.Run(ctx, homeDst, cwdDst, 0, nil, "--conversation", cid, "-p", "REAL_AGY_TURN_2_BETA", "--output-format", "json"); err != nil {
		t.Fatalf("resumed turn failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(capturedBodies) == 0 {
		t.Fatalf("expected mock Gemini POST request on resumed turn")
	}
	lastReq := capturedBodies[len(capturedBodies)-1]
	if !strings.Contains(lastReq, "REAL_AGY_TURN_1_ALPHA") || !strings.Contains(lastReq, "MOCK_GEMINI_REPLY_1") {
		t.Fatalf("resumed request missing turn 1 history: %s", lastReq)
	}
	if strings.Contains(lastReq, "repo-alpha") {
		t.Fatalf("resumed request leaked source CWD repo-alpha: %s", lastReq)
	}
	if !strings.Contains(lastReq, "repo-beta") {
		t.Fatalf("resumed request missing target CWD repo-beta: %s", lastReq)
	}
}
