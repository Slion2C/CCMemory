package sessions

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
