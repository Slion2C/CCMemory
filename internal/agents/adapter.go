// Package agents isolates the native transcript formats of the supported
// Agents from the catalog and web layers.
//
// Every adapter only ever opens native files for reading. It never writes,
// renames or touches the modification time of a transcript.
package agents

import (
	"fmt"
)

// WarningKind, Warning and their constructors live in warnings.go, so scanning
// and history share exactly one taxonomy.

// Info is the Agent-neutral identity the catalog needs from one transcript.
type Info struct {
	ID    string
	CWD   string
	Title string
	// Excluded marks a sub-agent conversation that must never be listed.
	Excluded bool
}

// Message is one displayable turn decoded from a native record. History
// paging and rendering build on this shape.
type Message struct {
	Role string `json:"role"`
	Text string `json:"text"`
	Time string `json:"time,omitempty"`
}

// Adapter is the seam between one native transcript format and the catalog.
//
// The catalog owns traversal (including the no-symlink guarantee); adapters
// own everything format-specific: which files are transcripts, where identity
// and titles live, how records decode, and how a session is resumed.
type Adapter interface {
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
	Inspect(path string, size int64) (Info, []Warning, error)
	// Decode converts one native JSONL record into displayable messages.
	Decode(line []byte) ([]Message, []Warning)
	// ResumeArgs returns the native CLI arguments that resume a session by ID.
	// A new session (empty ID) needs no resume arguments.
	ResumeArgs(id string) []string
}

// registry maps the public Agent identifier to its adapter. Adding an Agent is
// a single entry here; the catalog and UI never branch on the format.
var registry = map[string]Adapter{
	"codex":  codexAdapter{},
	"claude": claudeAdapter{},
}

// For returns the adapter for an Agent identifier.
func For(agent string) (Adapter, bool) {
	a, ok := registry[agent]
	return a, ok
}

// recording collects non-fatal record problems while an adapter inspects one
// transcript, so warnings are aggregated per kind instead of repeated per
// record. It is a thin wrapper over the shared Aggregator.
type recording struct {
	agg *Aggregator
}

func newRecording() *recording {
	return &recording{agg: NewAggregator()}
}

func (r *recording) corrupt(line int) {
	r.agg.Add(NewCorruptWarning(), line)
}

func (r *recording) truncated(line int) {
	r.agg.Add(NewTruncatedWarning(), line)
}

// problem classifies a JSON parse error as a torn write or real corruption.
func (r *recording) problem(err error, line int) {
	if jsonProblemKind(err) == Truncated {
		r.truncated(line)
		return
	}
	r.corrupt(line)
}

func (r *recording) unknown(typ string, line int) {
	r.agg.Add(NewUnsupportedWarning(fmt.Sprintf("记录类型 %q", typ)), line)
}

func (r *recording) oversized(limit string) {
	r.agg.Add(NewOversizedWarning(limit), 0)
}

// warnings renders the aggregated problems for the scan-warning panel.
func (r *recording) warnings() []Warning {
	return r.agg.Summaries(func(line int) string { return fmt.Sprintf("第 %d 行", line) })
}
