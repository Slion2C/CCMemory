package livesync

import (
	"context"
	"errors"
	"os"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

// errLostPublishACK is what a caller sees when the Hub accepted a publish but
// the receipt never arrived.
var errLostPublishACK = errors.New("lost live.publish receipt")

// recordingPublisher stands in for the Hub's live.publish. It keeps every
// request it receives. The first failNext calls apply nothing and return
// errLostPublishACK, which models a lost receipt.
type recordingPublisher struct {
	requests []lineage.Request
	failNext int
}

func (p *recordingPublisher) publish(_ context.Context, q lineage.Request) error {
	p.requests = append(p.requests, q)
	if p.failNext > 0 {
		p.failNext--
		return errLostPublishACK
	}
	return nil
}

// projectionRequest is the live.publish request the caller would persist for a
// projection batch. Its manifest is the envelope bytes.
func projectionRequest(t *testing.T, b ProjectionBatch) lineage.Request {
	t.Helper()
	raw, err := b.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return lineage.Request{
		Version: lineage.Version, Action: "live.publish", RequestID: "req-" + b.BatchID, LineageID: b.SourceKey,
		Live: lineage.NewLivePublish(lineage.KindProjection, b.BatchID, raw, b.Rebase, ""),
	}
}

// attachPublish builds the delta's live.publish request from its manifest file,
// as the app does before the first upload.
func attachPublish(t *testing.T, task DeltaTask, rebase bool, checkpoint string) DeltaTask {
	t.Helper()
	raw, err := os.ReadFile(task.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	task.Publish = &lineage.Request{
		Version: lineage.Version, Action: "live.publish", RequestID: "req-" + task.ID, LineageID: "lineage-1",
		Live: lineage.NewLivePublish(lineage.KindDelta, task.Manifest.BatchID, raw, rebase, checkpoint),
	}
	return task
}

// publishDelta sends an uploaded delta through PublishDelta to a Hub that accepts
// every batch, and returns the task at StatePublished.
func publishDelta(t *testing.T, ts TaskStore, task DeltaTask) DeltaTask {
	t.Helper()
	task = attachPublish(t, task, false, "")
	ok := func(context.Context, lineage.Request) error { return nil }
	out, err := PublishDelta(context.Background(), ok, ts, task)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
