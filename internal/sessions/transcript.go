package sessions

import "context"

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
