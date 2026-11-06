package runnerengine

import (
	"context"
	"os"
	"strings"
	"testing"

	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions/lineage"
)

func TestLocalCheckpointVerificationRequiresWholeCutAndHistory(t *testing.T) {
	for _, variant := range []string{"short-cut", "wrong-history", "wrong-native-key"} {
		t.Run(variant, func(t *testing.T) {
			f := newPersistFixture(t, 3)
			live := f.liveFor(t)
			ctx := context.Background()
			cp := manualCheckpoint(t, ctx, live, f)
			item := f.item
			switch variant {
			case "short-cut":
				raw, err := os.ReadFile(f.file)
				if err != nil {
					t.Fatal(err)
				}
				first := strings.SplitAfter(string(raw), "\n")[0]
				tr, err := lineage.ReadTranscript(ctx, strings.NewReader(first), live.adapters[item.Agent])
				if err != nil {
					t.Fatal(err)
				}
				// The digest still names the full frozen object; a cut describing
				// only its prefix must not be adopted as a full native baseline.
				cp.NativeCut = tr.Cut
				cp.CoversThrough = tr.Heads[len(tr.Heads)-1]
			case "wrong-history":
				cp.CoversThrough = lineage.EmptyHead()
			case "wrong-native-key":
				item.Key = "claude:22222222-2222-4222-8222-222222222222"
			}
			if _, ok, err := live.verifyCheckpoint(ctx, cp, item); err != nil || ok {
				t.Fatalf("invalid local checkpoint accepted=%v err=%v", ok, err)
			}
		})
	}
}

func TestDeltaInputRejectsNonRegularNativeSource(t *testing.T) {
	f := newPersistFixture(t, 1)
	live := f.liveFor(t)
	item := f.item
	item.File = t.TempDir()
	if _, err := live.deltaInput(context.Background(), item, livesync.Ledger{}); err == nil || !strings.Contains(err.Error(), "文件类型") {
		t.Fatalf("non-regular source must be refused before reading, got %v", err)
	}
}
