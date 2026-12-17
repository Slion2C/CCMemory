package sqlite

import (
	"agentrepo/internal/sessions/lineage"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// A Hub-created session owns a private project. Once its last session is
// deleted that project cannot be reached from the UI, so the deletion must not
// leave an empty catalog row behind.
func TestDeletingLastSessionPrunesItsProject(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	admin := lineage.Caller{Principal: "admin", Admin: true}
	c, err := f.svc.Projects(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Projects) != 1 {
		t.Fatalf("projects=%+v", c.Projects)
	}
	if err := f.svc.DeleteSession(ctx, admin, "x0"); err != nil {
		t.Fatal(err)
	}
	c, err = f.svc.Projects(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Projects) != 0 || len(c.Workspaces) != 0 {
		t.Fatalf("orphan catalog row kept: %+v", c)
	}
}

// A registered workspace is an operator-visible binding, not session data:
// deleting the session must keep the project so the directory stays reachable.
func TestDeletingSessionKeepsProjectWithRegisteredWorkspace(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	admin := lineage.Caller{Principal: "admin", Admin: true}
	if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		s, e := tx.State("x0")
		if e != nil {
			return e
		}
		s.DeviceWorkspaces = map[string]string{"a": "C:/keep"}
		return tx.PutState(s)
	}); err != nil {
		t.Fatal(err)
	}
	c, err := f.svc.Projects(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Projects) != 1 || len(c.Workspaces) != 1 {
		t.Fatalf("catalog=%+v", c)
	}
	if err := f.svc.DeleteSession(ctx, admin, "x0"); err != nil {
		t.Fatal(err)
	}
	c, err = f.svc.Projects(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Projects) != 1 || len(c.Workspaces) != 1 {
		t.Fatalf("registered workspace project pruned: %+v", c)
	}
}

// Historical catalogs may already contain projects whose session is gone. The
// idempotent migration removes them without touching an owned project.
func TestCatalogMigrationPrunesProjectWithoutOwners(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		c, e := tx.WorkspaceCatalog()
		if e != nil {
			return e
		}
		if c.Projects == nil {
			c.Projects = map[string]lineage.Project{}
		}
		if c.Workspaces == nil {
			c.Workspaces = map[string]lineage.ProjectWorkspace{}
		}
		c.Projects["project-orphan"] = lineage.Project{
			ID:       "project-orphan",
			Name:     "local:hub:gone",
			RepoKeys: []string{"local:hub:gone"},
			Defaults: map[string]string{},
		}
		return tx.PutWorkspaceCatalog(c)
	}); err != nil {
		t.Fatal(err)
	}
	if err := lineage.MigrateWorkspaceCatalog(ctx, f.store, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	kept := map[string]bool{}
	if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		c, e := tx.WorkspaceCatalog()
		if e != nil {
			return e
		}
		for id := range c.Projects {
			kept[id] = true
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if kept["project-orphan"] || len(kept) != 1 {
		t.Fatalf("kept=%v", kept)
	}
}

func TestProjectDefaultSharedBySessionsAndScopedPerProject(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	admin := lineage.Caller{Principal: "admin", Admin: true}
	if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		s, e := tx.State("x0")
		if e != nil {
			return e
		}
		s.DeviceWorkspaces = map[string]string{"a": "C:/demo"}
		if e = tx.PutState(s); e != nil {
			return e
		}
		s.ID = "same-project"
		s.DeviceWorkspaces = nil
		if e = tx.PutState(s); e != nil {
			return e
		}
		s.ID = "different-project"
		s.RepoKey = "git:host/org/other"
		s.DeviceWorkspaces = map[string]string{"a": "C:/other"}
		return tx.PutState(s)
	}); err != nil {
		t.Fatal(err)
	}
	catalog, err := f.svc.Projects(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Projects) != 2 || len(catalog.Workspaces) != 2 {
		t.Fatalf("catalog=%+v", catalog)
	}
	run, err := f.svc.StartInWorkspace(ctx, admin, "same-project", "a", "new-run", false, f.a.ID, "C:/demo", false)
	if err != nil || run.WorkspacePath != "C:/demo" || run.WorkspaceID == "" {
		t.Fatalf("run=%+v err=%v", run, err)
	}
	other, err := f.svc.StartInWorkspace(ctx, admin, "different-project", "a", "other-run", false, f.a.ID, "C:/other", false)
	if err != nil || other.WorkspacePath != "C:/other" {
		t.Fatalf("project defaults leaked: %+v %v", other, err)
	}
}

func TestProjectForkDefaultsAliasesAndAuthorization(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	admin := lineage.Caller{Principal: "admin", Admin: true}
	if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		s, e := tx.State("x0")
		if e != nil {
			return e
		}
		s.DeviceWorkspaces = map[string]string{"a": "C:/A/repo", "b": "C:/B/repo"}
		return tx.PutState(s)
	}); err != nil {
		t.Fatal(err)
	}
	c, err := f.svc.Projects(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	var project lineage.Project
	for _, p := range c.Projects {
		project = p
	}
	q := f.q("fork.create", f.b)
	q.ForkID, q.ForkCopyID = "child", "child-b"
	child := f.apply(q).State
	if child.ProjectID != project.ID || child.DeviceWorkspaces["b"] != "C:/B/repo" || child.DeviceWorkspaces["a"] != "" {
		t.Fatalf("fork bindings: %+v", child)
	}
	if err := f.svc.ResolveBranch(ctx, admin, "x0", "child", "promote"); err != nil {
		t.Fatal(err)
	}
	run, err := f.svc.StartInWorkspace(ctx, admin, "child", "a", "child-on-a", false, f.a.ID, "C:/A/repo", false, lineage.WorkspaceSelection{Mode: "bound"})
	if err != nil || run.WorkspacePath != "C:/A/repo" {
		t.Fatalf("%+v %v", run, err)
	}
	// The original session may prepare concurrently in the same directory.
	original, err := f.svc.StartInWorkspace(ctx, admin, "x0", "a", "original-on-a", false, f.a.ID, "C:/A/repo", false)
	if err != nil || original.WorkspaceID != run.WorkspaceID {
		t.Fatalf("shared workspace blocked: %+v %v", original, err)
	}
	// Changing a project default must not redirect an already reserved run.
	cmd := lineage.WorkspaceCommand{Action: "register", ProjectID: project.ID, DeviceID: "a", Path: "C:/A/other"}
	if err := f.svc.ChangeWorkspace(ctx, admin, cmd); err != nil {
		t.Fatal(err)
	}
	c, _ = f.svc.Projects(ctx, admin)
	var w lineage.ProjectWorkspace
	for _, candidate := range c.Workspaces {
		if candidate.Path == cmd.Path {
			w = candidate
		}
	}
	w.Status = "available"
	w.Kind = "repository"
	if err := f.svc.ReportWorkspaces(ctx, actor(f.a), f.a, []lineage.ProjectWorkspace{w}); err != nil {
		t.Fatal(err)
	}
	cmd.Action, cmd.WorkspaceID = "default", w.ID
	if err := f.svc.ChangeWorkspace(ctx, admin, cmd); err != nil {
		t.Fatal(err)
	}
	replay, err := f.svc.StartInWorkspace(ctx, admin, "child", "a", "child-on-a", false, f.a.ID, "C:/A/repo", false, lineage.WorkspaceSelection{Mode: "bound"})
	if err != nil || replay.WorkspacePath != run.WorkspacePath {
		t.Fatalf("replay redirected: %+v %v", replay, err)
	}
	if err := f.svc.ChangeWorkspace(ctx, actor(f.a), cmd); !errors.Is(err, lineage.ErrForbidden) {
		t.Fatal("runner changed default", err)
	}
	if err := f.svc.ReportWorkspaces(ctx, actor(f.b), f.b, []lineage.ProjectWorkspace{w}); !errors.Is(err, lineage.ErrForbidden) {
		t.Fatal("runner reported another device", err)
	}
	// A canonical path report folds an alias into the existing physical entry.
	w.Path = "c:/a/repo"
	if err := f.svc.ReportWorkspaces(ctx, actor(f.a), f.a, []lineage.ProjectWorkspace{w}); err != nil {
		t.Fatal(err)
	}
	c, _ = f.svc.Projects(ctx, admin)
	if len(c.Workspaces) != 2 {
		t.Fatalf("alias not folded: %+v", c.Workspaces)
	}
}

func TestIntegrationAbortRetryGetsNewReceiptAndUnblocksStart(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	admin := lineage.Caller{Principal: "admin", Admin: true}
	if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		st, e := tx.State("x0")
		if e != nil {
			return e
		}
		st.CurrentRun = "attempt"
		st.Runs["attempt"] = lineage.Run{ID: "attempt", Runtime: f.a, State: "not_started", Origin: "hub"}
		return tx.PutState(st)
	}); err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{"failed", "done"} {
		if err := f.svc.RequestIntegrationAbort(ctx, admin, "x0", "attempt"); err != nil {
			t.Fatal(err)
		}
		r := f.state().Runs["attempt"]
		if r.AbortAttempt == 0 || r.AbortIntegration != "pending" {
			t.Fatalf("%+v", r)
		}
		q := f.q("workspace.aborted", f.a)
		q.RunID = "attempt"
		q.Stage = stage
		q.RequestID = fmt.Sprintf("abort-attempt-%d", r.AbortAttempt)
		f.apply(q)
	}
	if r := f.state().Runs["attempt"]; r.AbortAttempt != 2 || r.AbortIntegration != "done" {
		t.Fatalf("%+v", r)
	}
	if _, err := f.svc.StartInWorkspace(ctx, admin, "x0", "a", "after-abort", false, f.a.ID, "C:/A/repo", false); err != nil {
		t.Fatal(err)
	}
}
