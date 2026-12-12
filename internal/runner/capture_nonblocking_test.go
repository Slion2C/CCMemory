package runner_test

import (
	"context"
	"testing"
	"time"

	"agentrepo/internal/runner"
	"agentrepo/internal/sessions/lineage"
)

// A checkpoint upload that never finishes must not hold Step. Step returns while the
// upload is blocked on the background worker, and the checkpoint lands once the
// upload is released.
func TestStepDoesNotWaitForCheckpointUpload(t *testing.T) {
	p, tr, id := protocolSetup(t)
	defer p.Close()
	configureProtocolCapture(t, p, tr, p.Source.(protocolSource).item)
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	upload := p.Publish
	p.Publish = func(ctx context.Context, token string, r runner.ProtocolReceipt) error {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return upload(ctx, token, r)
	}
	ctx := context.Background()
	admin := lineage.Caller{Principal: "admin", Admin: true}
	if _, err := tr.service.RequestCheckpoint(ctx, admin, id, "save-nonblocking", ""); err != nil {
		t.Fatal(err)
	}

	stepDone := make(chan error, 1)
	go func() { stepDone <- p.Step(ctx, "token") }()
	select {
	case err := <-stepDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("Step waited for a blocked checkpoint upload")
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("the capture pass never reached the upload")
	}

	close(release)
	p.WaitCaptures()
	s, err := tr.service.Get(ctx, protocolActor(), id)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Checkpoints) != 1 {
		t.Fatalf("the released upload must still produce the checkpoint: %+v", s.Checkpoints)
	}
}
