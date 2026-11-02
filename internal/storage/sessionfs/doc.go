// Package sessionfs reads session data from local files. Catalog scans native
// Agent homes, Source exposes its snapshot, HistoryReader pages transcripts,
// and LegacyAnnotations reads the old metadata.json import source.
//
// These reads do not modify source files. Agent-specific parsing is supplied
// through sessions.TranscriptAdapter; sessions decides when to refresh or import,
// and SQLite stores the resulting directory and management annotations.
package sessionfs
