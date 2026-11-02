package sqlite_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"agentrepo/internal/storage/sqlite"
)

func TestCanceledExecutionPollReleasesDatabaseFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agentrepo.db")
	st, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// Cancel while the driver's tiny SELECT is completing, as when a Runner
	// exits during its HTTP poll. Close must release the file on Windows too.
	for i := 0; i < 1000; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); time.Sleep(time.Microsecond); cancel() }()
		_, _ = st.ListExecutions(ctx)
		<-done
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("cancelled execution poll retained database handle: %v", err)
	}
}
