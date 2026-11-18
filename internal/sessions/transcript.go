package sessions

import (
	"context"
	"fmt"
	"os"
	"strings"
)

// Info is the Agent-neutral identity the catalog needs from one transcript.
type TranscriptInfo struct {
	ID    string
	CWD   string
	Title string
	// Excluded marks a sub-agent conversation that must never be listed.
	Excluded bool
}

// Adapter is the seam between one native transcript format and the catalog.
//
// The catalog owns traversal (including the no-symlink guarantee); adapters
// own everything format-specific: which files are transcripts, where identity
// and titles live, how records decode, and how a session is resumed.
type TranscriptAdapter interface {
	// Name is the stable Agent identifier used by the API and session keys.
	Name() string
	// RootDir returns the directory below the native home that holds
	// transcripts.
	RootDir(home string) string
	// Match reports whether rel, a slash-separated path below RootDir, is a
	// native session transcript.
	Match(rel string) bool
	// Titles returns optional native display names keyed by native session ID.
	Titles(home string) map[string]string
	// Inspect derives the shared identity from one transcript, reading only a
	// bounded prefix. size is the current file size.
	Inspect(path string, size int64) (TranscriptInfo, []Warning, error)
	// Decode converts one native JSONL record into displayable messages.
	Decode(line []byte) ([]Message, []Warning)
	// ResumeArgs returns the native CLI arguments that resume a session by ID.
	// A new session (empty ID) needs no resume arguments.
	ResumeArgs(id string) []string
}

// SessionIDValidator optionally overrides the default UUID check for an Agent
// whose native session IDs use a different safe identifier format.
type SessionIDValidator interface {
	ValidSessionID(id string) bool
}

// ValidSessionIDFor validates a native session ID for one Agent adapter
// (transcript, state or command adapter). It uses the adapter's
// SessionIDValidator when implemented and the UUID rule otherwise, and always
// rejects empty, oversized, path-like or NUL-containing IDs, because IDs end up
// in file names and session keys.
func ValidSessionIDFor(adapter any, id string) bool {
	v := adapter
	if !safeSessionID(id) {
		return false
	}
	if validator, ok := v.(SessionIDValidator); ok {
		return validator.ValidSessionID(id)
	}
	return ValidSessionID(id)
}

func safeSessionID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	if strings.Contains(id, "..") || strings.ContainsAny(id, "/\\\x00") {
		return false
	}
	return true
}

// PackageTranscriptRenderer is implemented by a TranscriptAdapter whose native
// state is an opaque package payload. It renders that payload as the same
// derived JSONL the adapter writes for normal discovery, so history uploaded
// from a frozen checkpoint package is exactly the transcript the package holds.
type PackageTranscriptRenderer interface {
	RenderPackage(payload []byte) ([][]byte, error)
}

// NewSessionIDGenerator is implemented by a TranscriptAdapter whose CLI accepts
// a caller-chosen identity for a new session. A managed launch mints one ID so
// the Hub can bind the native copy without guessing which session the Agent
// created; the same ID is what the CLI receives.
type NewSessionIDGenerator interface {
	// NewSessionID returns a fresh native session ID for a new launch.
	NewSessionID() (string, bool)
}

// RenderPackageFile writes adapter.RenderPackage(payload) as a JSONL file under
// dir and returns its path. The caller owns the file and must remove it.
func RenderPackageFile(dir string, adapter TranscriptAdapter, payload []byte) (string, error) {
	renderer, ok := adapter.(PackageTranscriptRenderer)
	if !ok {
		return "", fmt.Errorf("Agent %s 不支持从状态包渲染会话记录", adapter.Name())
	}
	lines, err := renderer.RenderPackage(payload)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	file, err := os.CreateTemp(dir, "rendered-transcript-*")
	if err != nil {
		return "", err
	}
	path := file.Name()
	for _, line := range lines {
		if _, err := file.Write(append(line, 10)); err != nil {
			_ = file.Close()
			_ = os.Remove(path)
			return "", err
		}
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

// TranscriptMaterializer is implemented by a TranscriptAdapter whose native
// store is not an append-only JSONL log. The adapter keeps one derived,
// append-only JSONL per native session under dir; discovery, history, live
// streams and checkpoints read those files instead of the native store.
type TranscriptMaterializer interface {
	// Materialize brings the derived logs of every session under the native
	// home up to date in dir. It must never write, migrate or lock the native
	// store. Non-fatal problems are returned as warnings.
	Materialize(ctx context.Context, home, dir string) ([]Warning, error)
	// MaterializeSession refreshes one session's derived log. Live streams and
	// history reads call it between polls.
	//
	// Both methods may be called concurrently for the same dir (a catalog scan,
	// a live stream and a history read); implementations must serialize their
	// own writes to one derived file.
	MaterializeSession(ctx context.Context, home, dir, id string) ([]Warning, error)
}
