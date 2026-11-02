package hub

import (
	"context"
	"testing"

	"agentrepo/internal/model"
)

func TestEventsRequireCurrentSessionRepository(t *testing.T) {
	svc, err := OpenHub(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	ctx := context.Background()
	device := svc.store.DeviceID()
	base := model.Session{Key: "event-session", ID: "id", Agent: "codex", Title: "title", CWD: "/repo", Project: "/repo", RepoKey: "git:host/old", RepoName: "old"}
	if err := svc.store.ReplaceDirectory(ctx, device, []model.Session{base}, nil); err != nil {
		t.Fatal(err)
	}
	oldBatch := model.RunnerFrame{SessionKey: base.Key, FileHeadHash: "old-head", EndOffset: 1, SyncedRecords: 1, Messages: []model.SyncedMessage{{LineOffset: 0, LineEndOffset: 1, MsgIndex: 0, Role: "user", Kind: "message", Text: "old"}}}
	_, oldSeq, err := svc.store.AppendHistoryBatch(ctx, device, oldBatch)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.store.ReplaceDirectory(ctx, device, []model.Session{{Key: base.Key, ID: base.ID, Agent: base.Agent, Title: base.Title, CWD: base.CWD, Project: base.Project, RepoKey: "git:host/new", RepoName: "new"}}, nil); err != nil {
		t.Fatal(err)
	}
	newBatch := model.RunnerFrame{SessionKey: base.Key, FileHeadHash: "new-head", EndOffset: 2, SyncedRecords: 1, Messages: []model.SyncedMessage{{LineOffset: 0, LineEndOffset: 2, MsgIndex: 0, Role: "user", Kind: "message", Text: "new"}}}
	_, newSeq, err := svc.store.AppendHistoryBatch(ctx, device, newBatch)
	if err != nil {
		t.Fatal(err)
	}
	events, err := svc.EventsAfter(ctx, []string{"git:host/new"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Seq != newSeq {
		t.Fatalf("restricted catchup returned old event: %+v old=%d new=%d", events, oldSeq, newSeq)
	}
	oldEvent := model.HubEvent{Seq: oldSeq, DeviceID: device, SessionKey: base.Key, RepoKey: "git:host/old"}
	if allowed, err := svc.AuthorizeEvent([]string{"git:host/new"}, oldEvent); err != nil || allowed {
		t.Fatalf("old live event allowed=%v err=%v", allowed, err)
	}
	newEvent := model.HubEvent{Seq: newSeq, DeviceID: device, SessionKey: base.Key, RepoKey: "git:host/new"}
	if allowed, err := svc.AuthorizeEvent([]string{"git:host/new"}, newEvent); err != nil || !allowed {
		t.Fatalf("current live event allowed=%v err=%v", allowed, err)
	}
}
