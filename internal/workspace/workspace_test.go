package workspace

import (
	"testing"
	"time"
)

func TestRegisterWorkspaceReusesNormalizedPath(t *testing.T) {
	catalog := WorkspaceCatalog{Projects: map[string]Project{"p": {ID: "p"}}, Workspaces: map[string]ProjectWorkspace{}}
	p := catalog.Projects["p"]
	first := RegisterWorkspace(&catalog, p, "A", `C:\Work\Repo`, time.Now())
	second := RegisterWorkspace(&catalog, catalog.Projects["p"], "A", `C:/work/repo/`, time.Now())
	if first.ID == "" || first.ID != second.ID {
		t.Fatalf("normalized paths must reuse one workspace: %+v / %+v", first, second)
	}
	if catalog.Workspaces[first.ID].ProjectID != "p" {
		t.Fatalf("workspace project = %+v", catalog.Workspaces[first.ID])
	}
}

func TestPathKeyIsCaseInsensitiveOnlyForDriveAndUNC(t *testing.T) {
	if PathKey(`C:\Work\Repo\`) != "c:/work/repo" {
		t.Fatalf("drive path = %q", PathKey(`C:\Work\Repo\`))
	}
	if PathKey("/Work/Repo/") != "/Work/Repo" {
		t.Fatalf("unix path = %q", PathKey("/Work/Repo/"))
	}
}
