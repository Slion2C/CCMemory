package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	auth "agentrepo/internal/auth"
	"agentrepo/internal/devices"
	"agentrepo/internal/sessions"
	"agentrepo/internal/testsupport"
)

func TestRepositoryScopesMatchKeyNameAndLegacyProject(t *testing.T) {
	svc, err := testsupport.OpenHub(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	svc.EnableAuth("admin-pass")
	srv := &Server{Sessions: svc, Blobs: svc.Blobs(), Auth: svc.Authenticator(), Devices: svc.DeviceHub(), AllowedHosts: Hosts("7433")}
	ctx := context.Background()
	for i, id := range []string{"dev-scoped-A", "dev-scoped-B"} {
		code, err := srv.Devices.CreatePairing(ctx, id, []string{"*"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = srv.Devices.Pair(ctx, devices.PairInput{Token: code.Token, DeviceID: id, RuntimeID: "runtime-scoped01"}); err != nil {
			t.Fatal(err)
		}
		cwd := []string{"/A/demo", "/B/demo"}[i]
		if err = srv.Devices.(*devices.Devices).ApplyWorkspaces(ctx, id, devices.Presence{Workspaces: []sessions.RepoWorkspace{{CWD: cwd, WorktreeRoot: cwd, RemoteURL: "https://host/org/demo.git", IsGit: true}}, Sessions: []sessions.Session{{Key: "codex:" + authIDA, ID: authIDA, CWD: cwd, Project: cwd, Updated: time.Now()}}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, grant := range []string{"git:host/org/demo", "demo", "/A/demo"} {
		t.Run(grant, func(t *testing.T) {
			token, _, _, err := srv.Auth.IssueToken(ctx, "scope", []string{grant})
			if err != nil {
				t.Fatal(err)
			}
			for _, alias := range []string{"git:host/org/demo", "demo", "/A/demo"} {
				for _, endpoint := range []string{"/api/sessions", "/api/repos"} {
					got := hubCall(t, srv, http.MethodGet, endpoint+"?repo="+url.QueryEscape(alias), token, "", "", nil)
					if got.Code != 200 {
						t.Fatalf("%s %s %d %s", grant, alias, got.Code, got.Body.String())
					}
					if grant == "/A/demo" && strings.Contains(got.Body.String(), "/B/demo") {
						t.Fatal("legacy path grant leaked another device mapping")
					}
				}
			}
			var denial string
			for _, target := range []string{"unapproved", "git:host/org/missing", "/B/secret"} {
				for _, endpoint := range []string{"/api/sessions", "/api/repos"} {
					got := hubCall(t, srv, http.MethodGet, endpoint+"?repo="+url.QueryEscape(target), token, "", "", nil)
					if got.Code != http.StatusForbidden {
						t.Fatalf("denial %d %s", got.Code, got.Body.String())
					}
					if denial == "" {
						denial = got.Body.String()
					} else if got.Body.String() != denial {
						t.Fatal("repo denials distinguishable")
					}
				}
			}
			got := hubCall(t, srv, http.MethodGet, "/api/repos", token, "", "", nil)
			var out struct{ Repositories []sessions.RepositorySummary }
			if json.Unmarshal(got.Body.Bytes(), &out) != nil || len(out.Repositories) != 1 {
				t.Fatalf("repos %s", got.Body.String())
			}
			want := 2
			if grant == "/A/demo" {
				want = 1
			}
			if len(out.Repositories[0].Workspaces) != want || out.Repositories[0].SessionCount != want {
				t.Fatalf("scoped count %+v", out)
			}
		})
	}
}

func TestRestrictedTokenRejectsAmbiguousLegacyShortName(t *testing.T) {
	svc, err := testsupport.OpenHub(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	svc.EnableAuth("admin-pass")
	srv := &Server{Sessions: svc, Blobs: svc.Blobs(), Auth: svc.Authenticator(), Devices: svc.DeviceHub(), AllowedHosts: Hosts("7433")}
	ctx := context.Background()
	for i, id := range []string{"dev-ambiguous-a", "dev-ambiguous-b"} {
		code, err := srv.Devices.CreatePairing(ctx, id, []string{"*"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = srv.Devices.Pair(ctx, devices.PairInput{Token: code.Token, DeviceID: id, RuntimeID: "runtime-" + id}); err != nil {
			t.Fatal(err)
		}
		cwd := []string{"/one/demo", "/two/demo"}[i]
		if err = srv.Devices.(*devices.Devices).ApplyWorkspaces(ctx, id, devices.Presence{
			Workspaces: []sessions.RepoWorkspace{{CWD: cwd, WorktreeRoot: cwd, RemoteURL: "https://host/org/" + string(rune('a'+i)) + "/demo.git", IsGit: true}},
			Sessions:   []sessions.Session{{Key: "codex:ambiguous-" + string(rune('a'+i)), CWD: cwd, Updated: time.Now()}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	items, _, err := svc.List()
	if err != nil || len(items) != 2 {
		t.Fatalf("ambiguous sessions = %+v %v", items, err)
	}
	token, _, _, err := srv.Auth.IssueToken(ctx, "ambiguous", []string{"demo"})
	if err != nil {
		t.Fatal(err)
	}
	got := hubCall(t, srv, http.MethodGet, "/api/sessions", token, "", "", nil)
	if got.Code != http.StatusOK || strings.Contains(got.Body.String(), "/one/demo") || strings.Contains(got.Body.String(), "/two/demo") {
		t.Fatalf("ambiguous alias leaked sessions: %d %s", got.Code, got.Body.String())
	}
	got = hubCall(t, srv, http.MethodGet, "/api/sessions?repo=demo", token, "", "", nil)
	if got.Code != http.StatusForbidden {
		t.Fatalf("ambiguous alias query status = %d %s", got.Code, got.Body.String())
	}
	for _, item := range items {
		path := "/api/sessions/" + url.PathEscape(item.Key) + "/history"
		got := hubCall(t, srv, http.MethodGet, path, token, "", "", nil)
		if got.Code != http.StatusForbidden {
			t.Fatalf("ambiguous session %q status = %d %s", item.Key, got.Code, got.Body.String())
		}
	}

	keyToken, _, _, err := srv.Auth.IssueToken(ctx, "stable", []string{items[0].RepoKey})
	if err != nil {
		t.Fatal(err)
	}
	for i, item := range items {
		if _, ok, err := svc.Authorize([]string{items[0].RepoKey}, item.Key); i == 0 {
			if err != nil || !ok {
				t.Fatalf("stable key did not authorize %q: ok=%v err=%v", item.Key, ok, err)
			}
		} else if ok || !errors.Is(err, auth.ErrForbidden) {
			t.Fatalf("stable key leaked %q: ok=%v err=%v", item.Key, ok, err)
		}
	}
	allowed := hubCall(t, srv, http.MethodGet, "/api/sessions/"+url.PathEscape(items[0].Key)+"/history", keyToken, "", "", nil)
	if allowed.Code == http.StatusForbidden {
		t.Fatalf("stable key was denied: %d %s", allowed.Code, allowed.Body.String())
	}
	denied := hubCall(t, srv, http.MethodGet, "/api/sessions/"+url.PathEscape(items[1].Key)+"/history", keyToken, "", "", nil)
	if denied.Code != http.StatusForbidden {
		t.Fatalf("other stable key status = %d %s", denied.Code, denied.Body.String())
	}
}

func TestRestrictedTokenCannotUseForgedRunnerProject(t *testing.T) {
	svc, err := testsupport.OpenHub(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	svc.EnableAuth("admin-pass")
	srv := &Server{Sessions: svc, Blobs: svc.Blobs(), Auth: svc.Authenticator(), Devices: svc.DeviceHub(), AllowedHosts: Hosts("7433")}
	ctx := context.Background()
	code, err := srv.Devices.CreatePairing(ctx, "secret-device", []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	const deviceID = "dev-forged-project-http"
	if _, err = srv.Devices.Pair(ctx, devices.PairInput{Token: code.Token, DeviceID: deviceID, RuntimeID: "runtime-forged-project-http"}); err != nil {
		t.Fatal(err)
	}
	if err = srv.Devices.(*devices.Devices).ApplyWorkspaces(ctx, deviceID, devices.Presence{
		Workspaces: []sessions.RepoWorkspace{{CWD: "/secret", WorktreeRoot: "/secret", RemoteURL: "https://host/org/secret.git", IsGit: true}},
		Sessions:   []sessions.Session{{Key: "codex:secret", ID: authIDA, CWD: "/secret", Project: "/allowed", Updated: time.Now()}},
	}); err != nil {
		t.Fatal(err)
	}
	token, _, _, err := srv.Auth.IssueToken(ctx, "restricted", []string{"/allowed"})
	if err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []string{"/api/sessions", "/api/repos"} {
		got := hubCall(t, srv, http.MethodGet, endpoint, token, "", "", nil)
		if got.Code != http.StatusOK || strings.Contains(got.Body.String(), "/secret") || strings.Contains(got.Body.String(), "codex:secret") {
			t.Fatalf("forged project leaked through %s: %d %s", endpoint, got.Code, got.Body.String())
		}
		got = hubCall(t, srv, http.MethodGet, endpoint+"?repo="+url.QueryEscape("/allowed"), token, "", "", nil)
		if got.Code != http.StatusForbidden || strings.Contains(got.Body.String(), "/secret") {
			t.Fatalf("forged project query through %s: %d %s", endpoint, got.Code, got.Body.String())
		}
	}
}

func TestRepositoryIdentityPreservesRepeatedGitSuffixEndToEnd(t *testing.T) {
	svc, err := testsupport.OpenHub(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	svc.EnableAuth("admin-pass")
	srv := &Server{Sessions: svc, Blobs: svc.Blobs(), Auth: svc.Authenticator(), Devices: svc.DeviceHub(), AllowedHosts: Hosts("7433")}
	ctx := context.Background()
	for i, remote := range []string{"https://host/org/demo.git.git", "https://host/org/demo.git"} {
		id := "dev-repeated-http-" + string(rune('a'+i))
		code, err := srv.Devices.CreatePairing(ctx, id, []string{"*"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = srv.Devices.Pair(ctx, devices.PairInput{Token: code.Token, DeviceID: id, RuntimeID: "runtime-" + id}); err != nil {
			t.Fatal(err)
		}
		cwd := "/work/demo-" + string(rune('a'+i))
		if err = srv.Devices.(*devices.Devices).ApplyWorkspaces(ctx, id, devices.Presence{
			Workspaces: []sessions.RepoWorkspace{{CWD: cwd, WorktreeRoot: cwd, RemoteURL: remote, IsGit: true}},
			Sessions:   []sessions.Session{{Key: "codex:repeated-" + string(rune('a'+i)), CWD: cwd, Project: cwd, Updated: time.Now()}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	token, _, _, err := srv.Auth.IssueToken(ctx, "all", []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	got := hubCall(t, srv, http.MethodGet, "/api/repos", token, "", "", nil)
	if got.Code != http.StatusOK {
		t.Fatalf("repos = %d %s", got.Code, got.Body.String())
	}
	var payload struct {
		Repositories []sessions.RepositorySummary `json:"repositories"`
	}
	if err := json.Unmarshal(got.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Repositories) != 2 {
		t.Fatalf("repeated .git suffixes were merged: %+v", payload.Repositories)
	}
	keys := map[string]bool{}
	for _, repo := range payload.Repositories {
		keys[repo.RepoKey] = true
		if len(repo.Workspaces) != 1 || repo.SessionCount != 1 {
			t.Fatalf("repository mapping lost during storage: %+v", repo)
		}
	}
	if !keys["git:host/org/demo"] || !keys["git:host/org/demo.git"] {
		t.Fatalf("unexpected repository keys: %v", keys)
	}
}
