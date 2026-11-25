package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"agentrepo/internal/platform/pathidentity"
	"agentrepo/internal/platform/safefs"
	"agentrepo/internal/terminal"
)

// Local mode owns ordinary Git worktrees on this machine. The Hub has no access
// to them: it has no local repository, and a remote browser must never be able
// to create or delete directories on the host.

// LocalWorktreeService is the Local-mode capability behind /api/local/worktrees.
// The composition root adapts the storage implementation, so transport never
// imports storage and keeps owning its own wire shape.
type LocalWorktreeService interface {
	Inspect(ctx context.Context, repositoryPath string, limit int) (LocalWorktreeSnapshot, error)
	Create(ctx context.Context, req LocalWorktreeCreate) (LocalWorktree, error)
	Remove(ctx context.Context, repositoryPath, worktreePath string, force bool) error
}

// Sentinel kinds the adapter reports. Transport owns them so it never compares
// errors from the storage layer.
var (
	ErrWorktreeNotGit   = errors.New("not a git worktree")
	ErrWorktreeInvalid  = errors.New("invalid worktree request")
	ErrWorktreeConflict = errors.New("worktree conflict")
	ErrWorktreeDirty    = errors.New("worktree has uncommitted changes")
	ErrWorktreeLocked   = errors.New("worktree is locked")
	ErrWorktreeMain     = errors.New("main worktree cannot be removed")
)

// LocalGitRef is one decoration on a commit.
type LocalGitRef struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// LocalGitCommit is one commit of the read-only graph.
type LocalGitCommit struct {
	SHA       string        `json:"sha"`
	Short     string        `json:"short"`
	Parents   []string      `json:"parents"`
	Summary   string        `json:"summary"`
	Date      time.Time     `json:"date"`
	Refs      []LocalGitRef `json:"refs"`
	Worktrees []string      `json:"worktrees"`
}

// LocalWorktree is one registered worktree plus the launch evidence this server
// owns: ActiveLaunchCount counts managed terminals whose working directory is
// this worktree (or below it), which blocks removal.
type LocalWorktree struct {
	Path              string `json:"path"`
	Head              string `json:"head"`
	Branch            string `json:"branch,omitempty"`
	Detached          bool   `json:"detached"`
	Bare              bool   `json:"bare"`
	IsMain            bool   `json:"isMain"`
	Dirty             bool   `json:"dirty"`
	StatusKnown       bool   `json:"statusKnown"`
	Locked            bool   `json:"locked"`
	LockReason        string `json:"lockReason,omitempty"`
	Prunable          bool   `json:"prunable"`
	PruneReason       string `json:"pruneReason,omitempty"`
	ActiveLaunchCount int    `json:"activeLaunchCount"`
}

// LocalWorktreeSnapshot is the GET payload.
type LocalWorktreeSnapshot struct {
	RepositoryRoot string           `json:"repositoryRoot"`
	MainRoot       string           `json:"mainRoot"`
	RepoName       string           `json:"repoName"`
	DefaultParent  string           `json:"defaultParent"`
	CurrentBranch  string           `json:"currentBranch,omitempty"`
	Worktrees      []LocalWorktree  `json:"worktrees"`
	Branches       []string         `json:"branches"`
	Commits        []LocalGitCommit `json:"commits"`
}

// LocalWorktreeCreate is one creation request. Path empty selects the default
// sibling directory; Branch empty creates a detached worktree.
type LocalWorktreeCreate struct {
	Repository   string `json:"repository"`
	Path         string `json:"path"`
	Branch       string `json:"branch"`
	CreateBranch bool   `json:"createBranch"`
	StartPoint   string `json:"startPoint"`
}

// activeWorktreeStatuses are the launch states that keep a worktree in use.
var activeWorktreeStatuses = map[string]bool{
	terminal.StatusOpening: true,
	terminal.StatusRunning: true,
	terminal.StatusUnknown: true,
}

// localWorktreesAvailable keeps the routes Local-only, exactly like the
// Tailscale proxy and the directory picker.
func (s *Server) localWorktreesAvailable() bool {
	return s.Auth == nil && s.LocalWorktrees != nil
}

func (s *Server) localWorktrees(w http.ResponseWriter, r *http.Request) {
	if !s.localWorktreesAvailable() {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	limit := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 0 {
			fail(w, http.StatusBadRequest, "提交数量上限无效")
			return
		}
		limit = value
	}
	snapshot, err := s.LocalWorktrees.Inspect(r.Context(), r.URL.Query().Get("repo"), limit)
	if err != nil {
		failWorktree(w, r, "无法读取工作树", err)
		return
	}
	if snapshot.Worktrees == nil {
		snapshot.Worktrees = []LocalWorktree{}
	}
	if snapshot.Branches == nil {
		snapshot.Branches = []string{}
	}
	if snapshot.Commits == nil {
		snapshot.Commits = []LocalGitCommit{}
	}
	for index := range snapshot.Worktrees {
		snapshot.Worktrees[index].ActiveLaunchCount = s.launchesIn(snapshot.Worktrees[index].Path)
	}
	response(w, snapshot)
}

func (s *Server) localWorktreeCreate(w http.ResponseWriter, r *http.Request) {
	if !s.localWorktreesAvailable() {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	var body struct {
		Repository   string `json:"repository"`
		Path         string `json:"path"`
		Branch       string `json:"branch"`
		CreateBranch bool   `json:"createBranch"`
		StartPoint   string `json:"startPoint"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	created, err := s.LocalWorktrees.Create(r.Context(), LocalWorktreeCreate{
		Repository:   body.Repository,
		Path:         body.Path,
		Branch:       body.Branch,
		CreateBranch: body.CreateBranch,
		StartPoint:   body.StartPoint,
	})
	if err != nil {
		failWorktree(w, r, "无法创建 worktree", err)
		return
	}
	created.ActiveLaunchCount = 0
	s.notifyChange("directory")
	response(w, map[string]any{"worktree": created})
}

func (s *Server) localWorktreeRemove(w http.ResponseWriter, r *http.Request) {
	if !s.localWorktreesAvailable() {
		fail(w, http.StatusNotFound, "接口不存在")
		return
	}
	var body struct {
		Repository string `json:"repository"`
		Path       string `json:"path"`
		Force      bool   `json:"force"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	target := strings.TrimSpace(body.Path)
	if target == "" {
		fail(w, http.StatusBadRequest, "缺少 worktree 路径")
		return
	}
	// A managed terminal inside the worktree outlives this request, so a forced
	// delete must never win over it: the user has to stop it first.
	if count := s.launchesIn(target); count > 0 {
		writeWorktreeFailure(w, http.StatusConflict, "worktree_in_use",
			"该工作树中仍有正在运行的终端，请先停止后再删除")
		return
	}
	if err := s.LocalWorktrees.Remove(r.Context(), body.Repository, target, body.Force); err != nil {
		failWorktree(w, r, "无法删除 worktree", err)
		return
	}
	s.notifyChange("directory")
	response(w, map[string]bool{"removed": true})
}

// launchesIn counts managed terminals whose working directory is path or a
// descendant of it. An exited or failed launch no longer holds the directory.
func (s *Server) launchesIn(path string) int {
	if s.Terminal == nil || strings.TrimSpace(path) == "" {
		return 0
	}
	root := pathidentity.NormalizeNative(path)
	count := 0
	for _, launch := range s.Terminal.States() {
		if !activeWorktreeStatuses[launch.Status] {
			continue
		}
		cwd := pathidentity.NormalizeNative(launch.CWD)
		if cwd == "" {
			continue
		}
		if pathidentity.SameNative(root, cwd) || safefs.Within(root, cwd) {
			count++
		}
	}
	return count
}

// writeWorktreeFailure answers one JSON error with a machine-readable code so
// the UI can offer the exact next step instead of parsing Chinese text.
func writeWorktreeFailure(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message, "code": code})
}

// failWorktree maps a service error to its status and code. An unrecognized
// failure becomes the generic 500 so no internal path leaks by accident.
func failWorktree(w http.ResponseWriter, r *http.Request, message string, err error) {
	switch {
	case errors.Is(err, ErrWorktreeInvalid):
		writeWorktreeFailure(w, http.StatusBadRequest, "invalid_worktree", err.Error())
	case errors.Is(err, ErrWorktreeNotGit):
		writeWorktreeFailure(w, http.StatusConflict, "not_git_repo", err.Error())
	case errors.Is(err, ErrWorktreeDirty):
		writeWorktreeFailure(w, http.StatusConflict, "worktree_dirty", err.Error())
	case errors.Is(err, ErrWorktreeLocked):
		writeWorktreeFailure(w, http.StatusConflict, "worktree_locked", err.Error())
	case errors.Is(err, ErrWorktreeMain):
		writeWorktreeFailure(w, http.StatusConflict, "worktree_main", err.Error())
	case errors.Is(err, ErrWorktreeConflict):
		writeWorktreeFailure(w, http.StatusConflict, "worktree_conflict", err.Error())
	default:
		failInternal(w, r, message, err)
	}
}
