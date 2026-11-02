package content

import (
	"testing"

	"agentrepo/internal/sessions"
)

func TestBlobRepositoryAliasesUseCompleteSessionCollection(t *testing.T) {
	items := []sessions.Session{
		{Key: "one", DeviceID: "device-a", RepoKey: "git:host/org/one", RepoName: "demo", Project: "/one/demo"},
		{Key: "two", DeviceID: "device-b", RepoKey: "git:host/org/two", RepoName: "demo", Project: "/two/demo"},
	}
	ambiguous := BlobCaller{Repos: []string{"demo"}, Sessions: items}
	if ambiguous.canProject("/one/demo") || ambiguous.canProject("/two/demo") {
		t.Fatal("ambiguous short name authorized a blob project")
	}
	stable := BlobCaller{Repos: []string{items[0].RepoKey}, Sessions: items}
	if !stable.canProject(items[0].Project) || stable.canProject(items[1].Project) {
		t.Fatal("stable repo key did not isolate blob projects")
	}
	unique := BlobCaller{Repos: []string{"demo"}, Sessions: items[:1]}
	if !unique.canProject(items[0].Project) {
		t.Fatal("unique short name did not authorize its blob project")
	}
}
