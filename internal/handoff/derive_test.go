package handoff_test

import (
	"encoding/json"
	"testing"
	"time"

	"agentrepo/internal/handoff"
)

func TestStatusSetsAreDerivedFromOneDefinition(t *testing.T) {
	active := map[handoff.Status]bool{}
	for _, status := range handoff.ActiveStatuses() {
		active[status] = true
		if !status.Active() {
			t.Fatalf("ActiveStatuses contains non-active %q", status)
		}
	}
	for _, status := range []handoff.Status{
		handoff.StatusRequested, handoff.StatusPreflighting, handoff.StatusStopping,
		handoff.StatusSummarizing, handoff.StatusSummaryReady, handoff.StatusTargetCreating,
	} {
		if !active[status] {
			t.Fatalf("ActiveStatuses omits %q", status)
		}
	}
	if t.Failed() {
		return
	}
	for _, status := range []handoff.Status{
		handoff.StatusReady, handoff.StatusFailed, handoff.StatusCancelled,
	} {
		if status.Active() || status.Cancellable() {
			t.Fatalf("terminal status %q reports active/cancellable", status)
		}
	}
	if handoff.StatusTargetCreating.Cancellable() {
		t.Fatal("target_creating is cancellable")
	}
	if !handoff.StatusSummaryReady.Cancellable() {
		t.Fatal("summary_ready is not cancellable")
	}
}

func TestRecordJSONExposesDerivedState(t *testing.T) {
	record := handoff.Record{
		ID:              "ho-1",
		Status:          handoff.StatusFailed,
		FailureCode:     handoff.FailurePreflightFailed,
		SourceLineageID: "lin-source",
		TargetAgent:     "codex",
		TargetDeviceID:  "dev-target",
		TargetCwd:       "/work/repo",
		CreatedAt:       time.Date(2026, 11, 8, 9, 0, 0, 0, time.UTC),
		UpdatedAt:       time.Date(2026, 11, 8, 9, 0, 0, 0, time.UTC),
	}
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Status       string `json:"status"`
		Active       bool   `json:"active"`
		Cancellable  bool   `json:"cancellable"`
		RetryLabel   string `json:"retryLabel"`
		RetryBlocked string `json:"retryBlocked"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Status != "failed" || decoded.Active || decoded.Cancellable {
		t.Fatalf("derived flags = %+v", decoded)
	}
	if decoded.RetryLabel != "重新预检" || decoded.RetryBlocked != "" {
		t.Fatalf("retry hint = %+v", decoded)
	}

	locked := record
	locked.FailureCode = handoff.FailureTargetCreateFailed
	locked.TargetCreateProof = handoff.TargetCreateProofUnknown
	raw, err = json.Marshal(locked)
	if err != nil {
		t.Fatal(err)
	}
	decoded = struct {
		Status       string `json:"status"`
		Active       bool   `json:"active"`
		Cancellable  bool   `json:"cancellable"`
		RetryLabel   string `json:"retryLabel"`
		RetryBlocked string `json:"retryBlocked"`
	}{}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.RetryLabel != "" || decoded.RetryBlocked == "" {
		t.Fatalf("locked retry hint = %+v", decoded)
	}
}

func TestFirstUserMessageSkipsPlatformPreamble(t *testing.T) {
	lines := []string{
		"{\"messages\":[{\"role\":\"user\",\"text\":\"<environment_context><cwd>E:\\\\repo</cwd></environment_context>\"}]}\n",
		"{\"messages\":[{\"role\":\"user\",\"text\":\"注入消息\"}]}\n",
	}
	got, ok := handoff.FirstUserMessage(lines)
	if !ok || got != "注入消息" {
		t.Fatalf("first genuine user message = %q, %v", got, ok)
	}
}

func TestFirstUserMessageSkipsMetadataRecords(t *testing.T) {
	lines := []string{
		"{\"messages\":[]}\n",
		"{\"messages\":[{\"role\":\"assistant\",\"text\":\"旧回复\"}]}\n",
		"{\"messages\":[{\"role\":\"user\",\"text\":\"注入消息\\n第二行\"}]}\n",
		"{\"messages\":[{\"role\":\"user\",\"text\":\"后面的消息\"}]}\n",
	}
	got, ok := handoff.FirstUserMessage(lines)
	if !ok || got != "注入消息\n第二行" {
		t.Fatalf("first user message = %q, %v", got, ok)
	}
	if _, ok := handoff.FirstUserMessage([]string{"not json\n", "{\"messages\":[]}\n"}); ok {
		t.Fatal("no user message reported as found")
	}
}
