package lineage

import (
	"context"
	"errors"
	"testing"
)

func admin() Caller { return Caller{Principal: "admin", Admin: true} }

func TestExplicitProjectPersistsWithoutSessionsOrWorkspaces(t *testing.T) {
	store := newMemStore()
	svc := New(store, Options{})
	p, err := svc.CreateProject(context.Background(), admin(), "minigame", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if p.Origin != "explicit" || p.Name != "minigame" {
		t.Fatalf("project = %+v", p)
	}
	catalog, err := svc.Projects(context.Background(), admin())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := catalog.Projects[p.ID]; !ok {
		t.Fatalf("explicit empty project was pruned: %+v", catalog)
	}
	if len(catalog.Workspaces) != 0 {
		t.Fatalf("unexpected workspaces: %+v", catalog.Workspaces)
	}
}

func TestProjectCreateWithWorkspaceIsIdempotentPerDirectory(t *testing.T) {
	store := newMemStore()
	svc := New(store, Options{})
	p, err := svc.CreateProject(context.Background(), admin(), "minigame", "a", "C:/minigame")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.RepoKeys) != 1 || p.RepoKeys[0] != "local:a:"+p.RepoKeys[0][len("local:a:"):] {
		t.Fatalf("repo keys = %+v", p.RepoKeys)
	}
	again, err := svc.CreateProject(context.Background(), admin(), "other", "a", "c:\\MINIGAME\\")
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != p.ID {
		t.Fatalf("same directory created a second project: %s != %s", again.ID, p.ID)
	}
	catalog, err := svc.Projects(context.Background(), admin())
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Workspaces) != 1 {
		t.Fatalf("workspaces = %+v", catalog.Workspaces)
	}
}

func TestStartRequiresExplicitWorkspaceAndCreatesProject(t *testing.T) {
	store := newMemStore(Runtime{DeviceID: "a", ID: "rt-a", Generation: 1})
	store.states["hub-one"] = State{
		ID: "hub-one", RepoKey: "local:hub:hub-one", Title: "hello",
		Runs: map[string]Run{}, Checkpoints: map[string]Checkpoint{}, IssuedClaims: map[string]Claim{},
		HistoryHead: EmptyHead(),
	}
	svc := New(store, Options{})
	if _, err := svc.StartInWorkspace(context.Background(), admin(), "hub-one", "a", "run-none", false, "rt-a", "", false); !errors.Is(err, ErrWorkspaceRequired) {
		t.Fatalf("start without workspace err = %v", err)
	}
	run, err := svc.StartInWorkspace(context.Background(), admin(), "hub-one", "a", "run-one", false, "rt-a", "C:/minigame", false)
	if err != nil {
		t.Fatal(err)
	}
	if run.WorkspacePath != "C:/minigame" || run.WorkspaceID == "" {
		t.Fatalf("run = %+v", run)
	}
	state := store.states["hub-one"]
	if _, ok := store.projects[state.ProjectID]; !ok {
		t.Fatalf("session project %q missing", state.ProjectID)
	}
	catalog, err := svc.Projects(context.Background(), admin())
	if err != nil {
		t.Fatal(err)
	}
	p := catalog.Projects[state.ProjectID]
	if p.Name != "minigame" || p.Origin != "discovered" {
		t.Fatalf("project = %+v", p)
	}
	if len(catalog.Workspaces) != 1 {
		t.Fatalf("workspaces = %+v", catalog.Workspaces)
	}
	if state.DeviceWorkspaces["a"] != "" && state.DeviceWorkspaces["a"] != "C:/minigame" {
		t.Fatalf("device workspace = %+v", state.DeviceWorkspaces)
	}
}

func TestDeleteProjectMovesSessionsToTarget(t *testing.T) {
	store := newMemStore()
	svc := New(store, Options{})
	source, err := svc.CreateProject(context.Background(), admin(), "minigame", "", "")
	if err != nil {
		t.Fatal(err)
	}
	target, err := svc.CreateProject(context.Background(), admin(), "target", "", "")
	if err != nil {
		t.Fatal(err)
	}
	store.states["s-one"] = State{
		ID: "s-one", RepoKey: "git:host/one", ProjectID: source.ID,
		Runs: map[string]Run{}, Checkpoints: map[string]Checkpoint{}, IssuedClaims: map[string]Claim{},
		HistoryHead: EmptyHead(),
	}
	result, err := svc.DeleteProject(context.Background(), admin(), source.ID, ProjectDeleteOptions{TargetProjectID: target.ID})
	if err != nil {
		t.Fatal(err)
	}
	if result.MovedTo != target.ID || len(result.Sessions) != 0 {
		t.Fatalf("result = %+v", result)
	}
	if got := store.states["s-one"].ProjectID; got != target.ID {
		t.Fatalf("session project = %s, want %s", got, target.ID)
	}
	catalog, err := svc.Projects(context.Background(), admin())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := catalog.Projects[source.ID]; ok {
		t.Fatal("source project survived")
	}
	if _, ok := catalog.Projects[target.ID]; !ok {
		t.Fatal("target project missing")
	}
}

func TestDeleteProjectDeletesSessionsAndRejectsBusy(t *testing.T) {
	store := newMemStore()
	svc := New(store, Options{})
	p, err := svc.CreateProject(context.Background(), admin(), "minigame", "", "")
	if err != nil {
		t.Fatal(err)
	}
	store.states["s-one"] = State{
		ID: "s-one", RepoKey: "git:host/one", ProjectID: p.ID,
		Runs: map[string]Run{}, Checkpoints: map[string]Checkpoint{}, IssuedClaims: map[string]Claim{},
		HistoryHead: EmptyHead(),
	}
	result, err := svc.DeleteProject(context.Background(), admin(), p.ID, ProjectDeleteOptions{DeleteSessions: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Sessions) != 1 || result.Sessions[0] != "s-one" {
		t.Fatalf("result = %+v", result)
	}
	if _, ok := store.states["s-one"]; ok {
		t.Fatal("session survived")
	}

	busy, err := svc.CreateProject(context.Background(), admin(), "busy", "", "")
	if err != nil {
		t.Fatal(err)
	}
	store.states["s-busy"] = State{
		ID: "s-busy", RepoKey: "git:host/busy", ProjectID: busy.ID,
		Runs: map[string]Run{"r": {ID: "r", State: "running"}}, Checkpoints: map[string]Checkpoint{},
		IssuedClaims: map[string]Claim{}, HistoryHead: EmptyHead(),
	}
	if _, err := svc.DeleteProject(context.Background(), admin(), busy.ID, ProjectDeleteOptions{DeleteSessions: true}); !errors.Is(err, ErrProjectBusy) {
		t.Fatalf("busy delete err = %v", err)
	}
}

func TestPlaceholderProjectIsRemovedAndUnstartedSessionUnassigned(t *testing.T) {
	store := newMemStore()
	store.states["hub-one"] = State{
		ID: "hub-one", RepoKey: "local:hub:hub-one", ProjectID: "project-placeholder",
		Runs: map[string]Run{}, Checkpoints: map[string]Checkpoint{}, IssuedClaims: map[string]Claim{},
		HistoryHead: EmptyHead(),
	}
	store.projects["project-placeholder"] = Project{
		ID: "project-placeholder", Name: "hub", RepoKeys: []string{"local:hub:hub-one"},
		Defaults: map[string]string{},
	}
	svc := New(store, Options{})
	catalog, err := svc.Projects(context.Background(), admin())
	if err != nil {
		t.Fatal(err)
	}
	if store.states["hub-one"].ProjectID != "" {
		t.Fatalf("unstarted placeholder session project = %q", store.states["hub-one"].ProjectID)
	}
	if _, ok := catalog.Projects["project-placeholder"]; ok {
		t.Fatal("placeholder project survived")
	}
}

func TestCreateSessionInProjectKeepsProjectForManualWorkspace(t *testing.T) {
	store := newMemStore(Runtime{DeviceID: "a", ID: "rt-a", Generation: 1})
	svc := New(store, Options{})
	project, err := svc.CreateProject(context.Background(), admin(), "minigame", "", "")
	if err != nil {
		t.Fatal(err)
	}
	view, err := svc.CreateSession(context.Background(), admin(), "hub-session-one", "hello", "claude", project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if view.State.ProjectID != project.ID {
		t.Fatalf("created session project = %q", view.State.ProjectID)
	}
	run, err := svc.StartInWorkspace(context.Background(), admin(), "hub-session-one", "a", "run-one", false, "rt-a", "C:/minigame", false)
	if err != nil {
		t.Fatal(err)
	}
	if run.WorkspacePath != "C:/minigame" {
		t.Fatalf("run = %+v", run)
	}
	catalog, err := svc.Projects(context.Background(), admin())
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Projects) != 1 {
		t.Fatalf("manual workspace spawned another project: %+v", catalog.Projects)
	}
	workspace := catalog.Workspaces[run.WorkspaceID]
	if workspace.ProjectID != project.ID || workspace.DeviceID != "a" {
		t.Fatalf("workspace = %+v", workspace)
	}
	if store.states["hub-session-one"].ProjectID != project.ID {
		t.Fatalf("session project changed to %q", store.states["hub-session-one"].ProjectID)
	}
}

func TestWorkspaceReportLearnsGitIdentity(t *testing.T) {
	rt := Runtime{DeviceID: "a", ID: "rt-a", Generation: 1}
	store := newMemStore(rt)
	svc := New(store, Options{})
	project, err := svc.CreateProject(context.Background(), admin(), "minigame", "a", "C:/minigame")
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := svc.Projects(context.Background(), admin())
	if err != nil {
		t.Fatal(err)
	}
	var workspace ProjectWorkspace
	for _, w := range catalog.Workspaces {
		if w.ProjectID == project.ID {
			workspace = w
		}
	}
	if workspace.ID == "" {
		t.Fatal("missing workspace")
	}
	err = svc.ReportWorkspaces(context.Background(), Caller{Principal: "device:a", DeviceID: "a", Admin: true}, rt, []ProjectWorkspace{{
		ID: workspace.ID, ProjectID: project.ID, DeviceID: "a", Path: "C:/minigame",
		Kind: "repository", Status: "available", RepoKey: "git:host/minigame",
	}})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err = svc.Projects(context.Background(), admin())
	if err != nil {
		t.Fatal(err)
	}
	updated := catalog.Projects[project.ID]
	found := false
	for _, key := range updated.RepoKeys {
		if key == "git:host/minigame" {
			found = true
		}
	}
	if !found {
		t.Fatalf("project did not learn the git alias: %+v", updated)
	}
	if got := catalog.Workspaces[workspace.ID]; got.RepoKey != "git:host/minigame" || got.Kind != "repository" {
		t.Fatalf("workspace = %+v", got)
	}
}
