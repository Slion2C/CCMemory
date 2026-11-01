package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/model"
	"agentrepo/internal/service/hub"
)

func TestRepositoryScopesMatchKeyNameAndLegacyProject(t *testing.T) {
	svc, err := hub.OpenHub(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	svc.EnableAuth("admin-pass")
	srv := &Server{Hub: svc, Auth: svc.Authenticator(), Devices: svc.DeviceHub(), AllowedHosts: Hosts("7433")}
	ctx := context.Background()
	for i, id := range []string{"dev-scoped-A", "dev-scoped-B"} {
		code, err := srv.Devices.CreatePairing(ctx, id, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = srv.Devices.Pair(ctx, model.PairRequest{Token: code.Token, DeviceID: id, RuntimeID: "runtime-scoped01"}); err != nil {
			t.Fatal(err)
		}
		cwd := []string{"/A/demo", "/B/demo"}[i]
		if err = srv.Devices.ApplyWorkspaces(ctx, id, model.RunnerFrame{Workspaces: []model.RepoWorkspace{{CWD: cwd, WorktreeRoot: cwd, RemoteURL: "https://host/org/demo.git", IsGit: true}}, Sessions: []model.Session{{Key: "codex:" + authIDA, ID: authIDA, CWD: cwd, Project: cwd, Updated: time.Now()}}}); err != nil {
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
			var out struct{ Repositories []model.RepositorySummary }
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
