package app

import (
	"bytes"
	"context"
	"errors"
	"log"
	"testing"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// A failed code upload must not cost the native checkpoint. Publish drops the binding,
// downgrades the checkpoint to partial, logs the reason, and still uploads the native
// objects with the native manifest last. The stop path copies the checkpoint after
// Publish. Scope: this test exercises Publish with an injected uploader and reads the
// resulting checkpoint value. It does not execute checkpoint.put, and it does not reach a
// real Hub. Landing on the Hub is not claimed by this test.
func TestCodeUploadFailureKeepsNativeCheckpointPartial(t *testing.T) {
	ctx := context.Background()
	cp, dataDir := captureCheckpointIn(t, Config{RunnerConfig: RunnerConfig{stateEngine: testVerifiedEngine(), resumeProbe: testVerifier{}}}, makeGitRepo(t))
	if cp.Code == nil || cp.Recoverability != "verified" {
		t.Fatalf("fixture must carry code evidence: recoverability=%q code=%v", cp.Recoverability, cp.Code)
	}

	var kinds []string
	prev := testCheckpointUpload
	testCheckpointUpload = func(hash, kind string) error {
		kinds = append(kinds, kind)
		if kind == "code-manifest" || kind == "code-bundle" {
			return errors.New("injected code upload failure")
		}
		return nil
	}
	t.Cleanup(func() { testCheckpointUpload = prev })
	var logs bytes.Buffer
	prevLog := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prevLog) })

	p := runnerProtocol(Config{DataDir: dataDir}, fixedSource{}, nil, nil, map[string]sessions.TranscriptAdapter{claude.Agent: claude.Transcript{}})
	r := runner.ProtocolReceipt{LineageID: "lineage-capture", Copy: lineage.Copy{ID: "copy-capture"}, Claim: cp.Claim, Checkpoint: &cp}
	if err := p.Publish(ctx, "tok", r); err != nil {
		t.Fatalf("native checkpoint must still publish: %v", err)
	}

	// The checkpoint that checkpoint.put would send.
	put := *r.Checkpoint
	if put.Code != nil {
		t.Fatalf("a failed code upload must drop the binding: %+v", put.Code)
	}
	if put.Recoverability != "partial" {
		t.Fatalf("recoverability = %q, want partial after a code upload failure", put.Recoverability)
	}
	if len(kinds) == 0 || kinds[len(kinds)-1] != agentstate.KindManifest {
		t.Fatalf("the native manifest must be uploaded last: %v", kinds)
	}
	if !bytes.Contains(logs.Bytes(), []byte("代码对象上传失败")) {
		t.Fatalf("the downgrade reason must be logged: %q", logs.String())
	}
}
