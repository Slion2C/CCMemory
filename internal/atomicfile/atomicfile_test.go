package atomicfile

import (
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

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		generations := []string{"a", "b", "c", "d"}
		for i := 0; i < 200; i++ {
			if err := Write(path, []byte(strings.Repeat(generations[i%len(generations)], 4096))); err != nil {
				t.Errorf("write: %v", err)
				return
			}
		}
		close(stop)
	}()
	for i := 0; i < 4; i++ {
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
					t.Errorf("read: %v", err)
					return
				}
				if len(data) != 4096 {
					t.Errorf("reader saw %d bytes, want one complete 4096-byte generation", len(data))
					return
				}
				first := data[0]
				for _, b := range data {
					if b != first {
						t.Errorf("reader saw a mixed document")
						return
					}
				}
			}
		}()
	}
	wg.Wait()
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
