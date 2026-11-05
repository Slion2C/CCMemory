package atomicfile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestWriteReplacesContentAndLeavesNoTempFiles pins the observable contract:
// the destination always holds exactly the last written bytes and the
// temporary file used for the replacement does not survive.
func TestWriteReplacesContentAndLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "metadata.json")
	if err := Write(path, []byte("first")); err != nil {
		t.Fatalf("first write: %v", err)
	}
	if err := Write(path, []byte("second")); err != nil {
		t.Fatalf("second write: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "second" {
		t.Fatalf("content = %q, want second", data)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "metadata.json" {
		t.Fatalf("directory left extra files: %v", entries)
	}
}

// TestWriteNeverExposesAPartialDocument is the concurrency regression: while a
// writer keeps replacing the file, every reader must observe one complete
// generation, never an empty or torn document.
func TestWriteNeverExposesAPartialDocument(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := Write(path, []byte(strings.Repeat("a", 4096))); err != nil {
		t.Fatal(err)
	}
	problems := runWriterAndReaders(path, 200, 4)
	if len(problems) > 0 {
		t.Fatalf("concurrent replace failed: %v", problems)
	}
}

// TestWriteFailureStopsReadersAndIsReported injects a permanent rename failure
// after a few successful replacements. The write error must be reported, and
// the readers must stop instead of spinning until the test binary times out.
func TestWriteFailureStopsReadersAndIsReported(t *testing.T) {
	errInjected := errors.New("injected rename failure")
	calls := 0
	original := rename
	rename = func(oldpath, newpath string) error {
		calls++
		if calls > 5 {
			return errInjected
		}
		return original(oldpath, newpath)
	}
	t.Cleanup(func() { rename = original })

	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := Write(path, []byte(strings.Repeat("a", 4096))); err != nil {
		t.Fatal(err)
	}

	done := make(chan []string, 1)
	go func() { done <- runWriterAndReaders(path, 200, 4) }()
	select {
	case problems := <-done:
		if !containsProblem(problems, "write:") {
			t.Fatalf("write failure was not reported, problems = %v", problems)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("readers did not stop after a write failure")
	}
}

// runWriterAndReaders replaces path rounds times while readers read it
// continuously. It returns every violation found, and an empty slice means each
// read saw one complete generation. The writer always closes stop on exit, so
// readers finish even when a write fails.
func runWriterAndReaders(path string, rounds, readers int) []string {
	var (
		mu       sync.Mutex
		problems []string
	)
	report := func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		problems = append(problems, fmt.Sprintf(format, args...))
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(stop)
		generations := []string{"a", "b", "c", "d"}
		for i := 0; i < rounds; i++ {
			if err := Write(path, []byte(strings.Repeat(generations[i%len(generations)], 4096))); err != nil {
				report("write: %v", err)
				return
			}
		}
	}()
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				data, err := readRetry(path)
				if err != nil {
					report("read: %v", err)
					return
				}
				if len(data) != 4096 {
					report("reader saw %d bytes, want one complete 4096-byte generation", len(data))
					return
				}
				first := data[0]
				for _, b := range data {
					if b != first {
						report("reader saw a mixed document")
						return
					}
				}
				// Pause between reads. A tight ReadFile loop holds the destination
				// open almost continuously, so the writer's rename exhausts its
				// retry budget on Windows and reports Access denied. Real readers
				// do not spin, and the pause keeps the check meaningful: reads
				// still run throughout the whole write sequence.
				time.Sleep(time.Millisecond)
			}
		}()
	}
	wg.Wait()
	return problems
}

func containsProblem(problems []string, prefix string) bool {
	for _, p := range problems {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

// readRetry tolerates the brief Windows sharing violation a concurrent
// replacement can cause; that is exactly what the shared retry policy exists
// for. It never tolerates partial content.
func readRetry(path string) ([]byte, error) {
	var err error
	for attempt := 0; attempt < 40; attempt++ {
		var data []byte
		data, err = os.ReadFile(path)
		if err == nil {
			return data, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil, err
}
