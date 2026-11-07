package statetest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	claude "agentrepo/internal/agents/claude"
	agentstate "agentrepo/internal/agentstate"
)

func rewriteString(t *testing.T, input string, opts agentstate.RewriteOptions) (string, agentstate.RewriteStats, error) {
	t.Helper()
	var out bytes.Buffer
	stats, err := claude.RewriteTranscript(context.Background(), strings.NewReader(input), &out, opts)
	return out.String(), stats, err
}

func windowsRewrite() agentstate.RewriteOptions {
	return agentstate.RewriteOptions{
		SourceCWD: `E:\project\AgentRepo`,
		SourceOS:  "windows",
		TargetCWD: "/home/lin/repo",
	}
}

func TestRewriteTranscriptReplacesOnlyTopLevelCWD(t *testing.T) {
	input := `{"type":"user","cwd":"E:\\project\\AgentRepo","version":"2.1.316","message":{"content":"hi"}}` + "\n"
	want := `{"type":"user","cwd":"/home/lin/repo","version":"2.1.316","message":{"content":"hi"}}` + "\n"
	got, stats, err := rewriteString(t, input, windowsRewrite())
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	if stats.Rewritten != 1 || stats.Lines != 1 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestRewriteTranscriptPreservesWhitespaceAndKeyOrder(t *testing.T) {
	input := `{ "zeta" : 1 , "cwd" : "E:\\project\\AgentRepo" , "alpha" : [1, 2, {"cwd":"nested"}] }` + "\n"
	want := `{ "zeta" : 1 , "cwd" : "/home/lin/repo" , "alpha" : [1, 2, {"cwd":"nested"}] }` + "\n"
	got, _, err := rewriteString(t, input, windowsRewrite())
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestRewriteTranscriptIgnoresNestedCWDAndStringValues(t *testing.T) {
	input := `{"outer":{"cwd":"E:\\project\\AgentRepo"},"note":"cwd","cwd":"E:\\project\\AgentRepo"}` + "\n"
	want := `{"outer":{"cwd":"E:\\project\\AgentRepo"},"note":"cwd","cwd":"/home/lin/repo"}` + "\n"
	got, stats, err := rewriteString(t, input, windowsRewrite())
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	if stats.Rewritten != 1 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestRewriteTranscriptReplacesDuplicateCWDMembers(t *testing.T) {
	input := `{"cwd":"E:\\project\\AgentRepo","cwd":"e:/project/AgentRepo"}` + "\n"
	got, stats, err := rewriteString(t, input, windowsRewrite())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(got, `"/home/lin/repo"`) != 2 {
		t.Fatalf("got %q", got)
	}
	if stats.Rewritten != 2 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestRewriteTranscriptWindowsComparisonIsLenient(t *testing.T) {
	input := `{"cwd":"e:\\PROJECT\\agentrepo"}` + "\n"
	got, _, err := rewriteString(t, input, windowsRewrite())
	if err != nil {
		t.Fatal(err)
	}
	if got != `{"cwd":"/home/lin/repo"}`+"\n" {
		t.Fatalf("got %q", got)
	}
}

func TestRewriteTranscriptPosixComparisonIsExact(t *testing.T) {
	opts := agentstate.RewriteOptions{SourceCWD: "/home/a/x", SourceOS: "linux", TargetCWD: "/srv/y"}
	got, _, err := rewriteString(t, `{"cwd":"/home/a/x"}`+"\n", opts)
	if err != nil {
		t.Fatal(err)
	}
	if got != `{"cwd":"/srv/y"}`+"\n" {
		t.Fatalf("got %q", got)
	}
	if _, _, err := rewriteString(t, `{"cwd":"/HOME/a/x"}`+"\n", opts); !errors.Is(err, agentstate.ErrSessionMismatch) {
		t.Fatalf("case change must not match on POSIX: %v", err)
	}
}

func TestRewriteTranscriptEmptyCWDStaysUnchanged(t *testing.T) {
	input := `{"cwd":"","version":"2.1.316"}` + "\n"
	got, stats, err := rewriteString(t, input, windowsRewrite())
	if err != nil {
		t.Fatal(err)
	}
	if got != input {
		t.Fatalf("got %q", got)
	}
	if stats.MissingCWD != 1 || stats.Rewritten != 0 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestRewriteTranscriptRejectsOtherCWD(t *testing.T) {
	_, _, err := rewriteString(t, `{"cwd":"E:\\project\\Other"}`+"\n", windowsRewrite())
	if !errors.Is(err, agentstate.ErrSessionMismatch) {
		t.Fatalf("error = %v", err)
	}
	if _, _, err := rewriteString(t, `{"cwd":null}`+"\n", windowsRewrite()); !errors.Is(err, agentstate.ErrSessionMismatch) {
		t.Fatalf("non-string cwd error = %v", err)
	}
}

func TestRewriteTranscriptPreservesCRLFAndBOM(t *testing.T) {
	input := "\xEF\xBB\xBF" + `{"cwd":"E:\\project\\AgentRepo"}` + "\r\n"
	got, _, err := rewriteString(t, input, windowsRewrite())
	if err != nil {
		t.Fatal(err)
	}
	want := "\xEF\xBB\xBF" + `{"cwd":"/home/lin/repo"}` + "\r\n"
	if got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}

func TestRewriteTranscriptPreservesMalformedAndBlankLines(t *testing.T) {
	input := "not json\n\n" + `{"cwd":"E:\\project\\AgentRepo"}` + "\n"
	got, stats, err := rewriteString(t, input, windowsRewrite())
	if err != nil {
		t.Fatal(err)
	}
	want := "not json\n\n" + `{"cwd":"/home/lin/repo"}` + "\n"
	if got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	if stats.Malformed != 1 || stats.Lines != 3 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestRewriteTranscriptEncodesTargetSafely(t *testing.T) {
	opts := agentstate.RewriteOptions{SourceCWD: `E:\project\AgentRepo`, SourceOS: "windows", TargetCWD: "/tmp/引号\"x"}
	got, _, err := rewriteString(t, `{"cwd":"E:\\project\\AgentRepo"}`+"\n", opts)
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid([]byte(got)) {
		t.Fatalf("rewritten line is not valid JSON: %q", got)
	}
	var record struct {
		CWD string `json:"cwd"`
	}
	if err := json.Unmarshal([]byte(got), &record); err != nil || record.CWD != opts.TargetCWD {
		t.Fatalf("decoded cwd = %q, %v", record.CWD, err)
	}
}

func TestRewriteTranscriptSecondPassIsStable(t *testing.T) {
	first := `{"cwd":"/home/lin/repo"}` + "\n"
	opts := agentstate.RewriteOptions{SourceCWD: "/home/lin/repo", SourceOS: "linux", TargetCWD: "/home/lin/repo"}
	got, stats, err := rewriteString(t, first, opts)
	if err != nil {
		t.Fatal(err)
	}
	if got != first || stats.Rewritten != 1 {
		t.Fatalf("got %q, stats %+v", got, stats)
	}
}

func TestRewriteTranscriptRejectsOversizedRecord(t *testing.T) {
	input := strings.Repeat("x", agentstate.MaxLineBytes+1) + "\n"
	if _, _, err := rewriteString(t, input, windowsRewrite()); !errors.Is(err, agentstate.ErrOversizedRecord) {
		t.Fatalf("error = %v", err)
	}
}
