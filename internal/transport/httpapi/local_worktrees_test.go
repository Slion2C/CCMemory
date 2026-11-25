package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/terminal"
)

type fakeLocalWorktrees struct {
	snapshot    LocalWorktreeSnapshot
	inspectErr  error
	inspectRepo string
	inspectLim  int
	inspectCall int

	created   LocalWorktree
	createErr error
	createReq LocalWorktreeCreate

	removeErr   error
	removeRepo  string
	removePath  string
	removeForce bool
	removeCall  int
}

func (f *fakeLocalWorktrees) Inspect(_ context.Context, repositoryPath string, limit int) (LocalWorktreeSnapshot, error) {
	f.inspectCall++
	f.inspectRepo, f.inspectLim = repositoryPath, limit
	return f.snapshot, f.inspectErr
}

func (f *fakeLocalWorktrees) Create(_ context.Context, req LocalWorktreeCreate) (LocalWorktree, error) {
	f.createReq = req
	return f.created, f.createErr
}

func (f *fakeLocalWorktrees) Remove(_ context.Context, repositoryPath, worktreePath string, force bool) error {
	f.removeCall++
	f.removeRepo, f.removePath, f.removeForce = repositoryPath, worktreePath, force
	return f.removeErr
}

// fakeTerminalState only implements the launch view these handlers read.
type fakeTerminalState struct {
	TerminalService
	states []terminal.Launch
}

func (f *fakeTerminalState) States() []terminal.Launch { return f.states }

func localWorktreeServer(capability LocalWorktreeService, states ...terminal.Launch) *Server {
	s := &Server{AllowedHosts: Hosts("7433"), LocalWorktrees: capability}
	if len(states) > 0 {
		s.Terminal = &fakeTerminalState{states: states}
	}
	return s
}

func decodeJSON(t *testing.T, body []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(body, dst); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
}

func TestLocalWorktreesReportsSnapshotWithLaunchCounts(t *testing.T) {
	worktree := filepath.Join(t.TempDir(), "demo-wt")
	capability := &fakeLocalWorktrees{snapshot: LocalWorktreeSnapshot{
		RepositoryRoot: worktree,
		MainRoot:       worktree,
		RepoName:       "demo",
		DefaultParent:  filepath.Dir(worktree),
		CurrentBranch:  "main",
		Worktrees:      []LocalWorktree{{Path: worktree, Branch: "main", IsMain: true, StatusKnown: true}},
		Branches:       []string{"main", "feat/x"},
		Commits: []LocalGitCommit{{
			SHA:       "0123456789012345678901234567890123456789",
			Short:     "0123456",
			Parents:   []string{},
			Summary:   "chore: first",
			Date:      time.Unix(1700000000, 0).UTC(),
			Refs:      []LocalGitRef{{Kind: "head", Name: "HEAD"}, {Kind: "branch", Name: "main"}},
			Worktrees: []string{worktree},
		}},
	}}
	states := []terminal.Launch{
		{ID: "a", Status: "running", CWD: worktree},
		{ID: "b", Status: "opening", CWD: filepath.Join(worktree, "sub")},
		{ID: "c", Status: "exited", CWD: worktree},
		{ID: "d", Status: "running", CWD: worktree + "-other"},
	}
	w := serve(t, localWorktreeServer(capability, states...), "GET",
		"/api/local/worktrees?repo="+worktree+"&limit=7", "127.0.0.1:7433", "", "", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d %s", w.Code, w.Body.String())
	}
	var payload LocalWorktreeSnapshot
	decodeJSON(t, w.Body.Bytes(), &payload)
	if capability.inspectRepo != worktree || capability.inspectLim != 7 {
		t.Fatalf("inspect args = %q / %d", capability.inspectRepo, capability.inspectLim)
	}
	if len(payload.Worktrees) != 1 {
		t.Fatalf("worktrees = %+v", payload.Worktrees)
	}
	// A running and an opening launch live inside the worktree; an exited one and
	// a same-prefix sibling directory must not count.
	if payload.Worktrees[0].ActiveLaunchCount != 2 {
		t.Fatalf("active launches = %d, want 2", payload.Worktrees[0].ActiveLaunchCount)
	}
	if len(payload.Commits) != 1 || payload.Commits[0].Refs[0].Kind != "head" {
		t.Fatalf("commits = %+v", payload.Commits)
	}
	body := w.Body.String()
	if !containsAll(body, `"worktrees":[`, `"branches":["main","feat/x"]`, `"commits":[`, `"defaultParent":`) {
		t.Fatalf("payload shape = %s", body)
	}
}

func TestLocalWorktreesSerializesEmptyArrays(t *testing.T) {
	capability := &fakeLocalWorktrees{}
	w := serve(t, localWorktreeServer(capability), "GET", "/api/local/worktrees?repo=ignored",
		"127.0.0.1:7433", "", "", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{`"worktrees":[]`, `"branches":[]`, `"commits":[]`} {
		if !containsAll(body, want) {
			t.Fatalf("payload = %s, missing %s", body, want)
		}
	}
}

func TestLocalWorktreesRejectsInvalidLimit(t *testing.T) {
	for _, value := range []string{"abc", "-2"} {
		capability := &fakeLocalWorktrees{}
		w := serve(t, localWorktreeServer(capability), "GET",
			"/api/local/worktrees?repo=/repo&limit="+value, "127.0.0.1:7433", "", "", "", "")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("limit %q status = %d, want 400", value, w.Code)
		}
		if capability.inspectCall != 0 {
			t.Fatalf("limit %q reached the capability", value)
		}
	}
}

func TestLocalWorktreeCreateForwardsRequest(t *testing.T) {
	root := t.TempDir()
	capability := &fakeLocalWorktrees{created: LocalWorktree{
		Path: filepath.Join(root, "wt"), Branch: "feat/x", Head: "abc", StatusKnown: true,
	}}
	body, _ := json.Marshal(LocalWorktreeCreate{
		Repository: root, Path: filepath.Join(root, "wt"), Branch: "feat/x",
		CreateBranch: true, StartPoint: "abc",
	})
	w := serve(t, localWorktreeServer(capability), "POST", "/api/local/worktrees",
		"127.0.0.1:7433", "", "", "application/json", string(body))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d %s", w.Code, w.Body.String())
	}
	if capability.createReq.Repository != root || !capability.createReq.CreateBranch ||
		capability.createReq.Branch != "feat/x" || capability.createReq.StartPoint != "abc" {
		t.Fatalf("create request = %+v", capability.createReq)
	}
	if !containsAll(w.Body.String(), `"worktree":`, `"branch":"feat/x"`) {
		t.Fatalf("payload = %s", w.Body.String())
	}
}

func TestLocalWorktreeCreateRejectsUnknownFields(t *testing.T) {
	capability := &fakeLocalWorktrees{}
	w := serve(t, localWorktreeServer(capability), "POST", "/api/local/worktrees",
		"127.0.0.1:7433", "", "", "application/json", `{"repository":"/repo","unexpected":true}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
	if capability.createReq.Repository != "" {
		t.Fatalf("capability was called: %+v", capability.createReq)
	}
}

func TestLocalWorktreeCreateMapsServiceErrors(t *testing.T) {
	for _, test := range []struct {
		err    error
		status int
		code   string
	}{
		{&worktreeKindError{kind: ErrWorktreeNotGit, message: "该目录不是 Git 仓库"}, http.StatusConflict, "not_git_repo"},
		{&worktreeKindError{kind: ErrWorktreeInvalid, message: "目标路径必须是绝对路径"}, http.StatusBadRequest, "invalid_worktree"},
		{&worktreeKindError{kind: ErrWorktreeConflict, message: "分支已存在"}, http.StatusConflict, "worktree_conflict"},
		{&worktreeKindError{kind: ErrWorktreeDirty, message: "含未提交改动"}, http.StatusConflict, "worktree_dirty"},
		{&worktreeKindError{kind: ErrWorktreeLocked, message: "已锁定"}, http.StatusConflict, "worktree_locked"},
		{&worktreeKindError{kind: ErrWorktreeMain, message: "主工作树"}, http.StatusConflict, "worktree_main"},
	} {
		capability := &fakeLocalWorktrees{createErr: test.err}
		w := serve(t, localWorktreeServer(capability), "POST", "/api/local/worktrees",
			"127.0.0.1:7433", "", "", "application/json", `{"repository":"/repo","path":"/repo-wt"}`)
		if w.Code != test.status {
			t.Fatalf("%s status = %d, want %d", test.code, w.Code, test.status)
		}
		var failure struct {
			Error string `json:"error"`
			Code  string `json:"code"`
		}
		decodeJSON(t, w.Body.Bytes(), &failure)
		if failure.Code != test.code || failure.Error == "" {
			t.Fatalf("failure = %+v, want code %q", failure, test.code)
		}
	}
}

func TestLocalWorktreeCreateHidesInternalFailure(t *testing.T) {
	capability := &fakeLocalWorktrees{createErr: errors.New("C:\\secret\\path is unreadable")}
	w := serve(t, localWorktreeServer(capability), "POST", "/api/local/worktrees",
		"127.0.0.1:7433", "", "", "application/json", `{"repository":"/repo"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", w.Code)
	}
	if containsAll(w.Body.String(), "secret") {
		t.Fatalf("internal path leaked: %s", w.Body.String())
	}
}

func TestLocalWorktreeRemoveRequiresPath(t *testing.T) {
	capability := &fakeLocalWorktrees{}
	w := serve(t, localWorktreeServer(capability), "POST", "/api/local/worktrees/remove",
		"127.0.0.1:7433", "", "", "application/json", `{"repository":"/repo","path":" "}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
	if capability.removeCall != 0 {
		t.Fatal("capability was called without a path")
	}
}

func TestLocalWorktreeRemoveBlockedByActiveTerminalEvenWhenForced(t *testing.T) {
	root := t.TempDir()
	worktree := filepath.Join(root, "wt")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"opening", "running", "unknown"} {
		capability := &fakeLocalWorktrees{}
		states := []terminal.Launch{{ID: "a", Status: status, CWD: filepath.Join(worktree, "sub")}}
		body, _ := json.Marshal(map[string]any{"repository": root, "path": worktree, "force": true})
		w := serve(t, localWorktreeServer(capability, states...), "POST", "/api/local/worktrees/remove",
			"127.0.0.1:7433", "", "", "application/json", string(body))
		if w.Code != http.StatusConflict {
			t.Fatalf("%s status = %d %s", status, w.Code, w.Body.String())
		}
		var failure struct {
			Code string `json:"code"`
		}
		decodeJSON(t, w.Body.Bytes(), &failure)
		if failure.Code != "worktree_in_use" {
			t.Fatalf("%s code = %q", status, failure.Code)
		}
		if capability.removeCall != 0 {
			t.Fatalf("%s reached the capability", status)
		}
	}
}

func TestLocalWorktreeRemoveRunsWhenNoTerminalHoldsIt(t *testing.T) {
	root := t.TempDir()
	worktree := filepath.Join(root, "wt")
	states := []terminal.Launch{
		{ID: "a", Status: "exited", CWD: worktree},
		{ID: "b", Status: "failed", CWD: worktree},
		{ID: "c", Status: "running", CWD: worktree + "-sibling"},
	}
	capability := &fakeLocalWorktrees{}
	body, _ := json.Marshal(map[string]any{"repository": root, "path": worktree})
	w := serve(t, localWorktreeServer(capability, states...), "POST", "/api/local/worktrees/remove",
		"127.0.0.1:7433", "", "", "application/json", string(body))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d %s", w.Code, w.Body.String())
	}
	if capability.removeCall != 1 || capability.removePath != worktree || capability.removeForce {
		t.Fatalf("remove args = %+v", capability)
	}
	if !containsAll(w.Body.String(), `"removed":true`) {
		t.Fatalf("payload = %s", w.Body.String())
	}
}

func TestLocalWorktreeRemoveMapsDirtyFailure(t *testing.T) {
	root := t.TempDir()
	worktree := filepath.Join(root, "wt")
	capability := &fakeLocalWorktrees{removeErr: &worktreeKindError{kind: ErrWorktreeDirty, message: "含未提交的改动"}}
	body, _ := json.Marshal(map[string]any{"repository": root, "path": worktree, "force": false})
	w := serve(t, localWorktreeServer(capability), "POST", "/api/local/worktrees/remove",
		"127.0.0.1:7433", "", "", "application/json", string(body))
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", w.Code)
	}
	var failure struct {
		Code string `json:"code"`
	}
	decodeJSON(t, w.Body.Bytes(), &failure)
	if failure.Code != "worktree_dirty" {
		t.Fatalf("code = %q", failure.Code)
	}
}

// worktreeKindError is the adapter shape the composition root produces.
type worktreeKindError struct {
	kind    error
	message string
}

func (e *worktreeKindError) Error() string { return e.message }

func (e *worktreeKindError) Unwrap() error { return e.kind }

func TestLocalWorktreeRoutesOnlyExistInLocalMode(t *testing.T) {
	capability := &fakeLocalWorktrees{}
	s := &Server{AllowedHosts: Hosts("7434"), LocalWorktrees: capability, Auth: &hubAuthStub{}}
	root := t.TempDir()
	for _, request := range []struct {
		method string
		path   string
		body   string
	}{
		{"GET", "/api/local/worktrees?repo=" + root, ""},
		{"POST", "/api/local/worktrees", `{"repository":"` + root + `"}`},
		{"POST", "/api/local/worktrees/remove", `{"repository":"` + root + `","path":"` + root + `"}`},
	} {
		w := serve(t, s, request.method, request.path, "127.0.0.1:7434", "", "", "application/json", request.body)
		if w.Code == http.StatusOK {
			t.Fatalf("%s %s succeeded in hub mode: %s", request.method, request.path, w.Body.String())
		}
		switch w.Code {
		case http.StatusNotFound, http.StatusUnauthorized, http.StatusForbidden:
		default:
			t.Fatalf("%s %s status = %d, want a refusal", request.method, request.path, w.Code)
		}
	}
	if capability.inspectCall != 0 || capability.removeCall != 0 || capability.createReq.Repository != "" {
		t.Fatal("hub mode reached the capability")
	}
}

func TestLocalWorktreesAbsentCapabilityIsNotFound(t *testing.T) {
	w := serve(t, &Server{AllowedHosts: Hosts("7433")}, "GET", "/api/local/worktrees?repo=/repo",
		"127.0.0.1:7433", "", "", "", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
}

func containsAll(haystack string, needles ...string) bool {
	for _, needle := range needles {
		if !strings.Contains(haystack, needle) {
			return false
		}
	}
	return true
}
