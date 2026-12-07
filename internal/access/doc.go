// Package access decides whether a repository, project, session or content
// object may be read or written. It is the single authorization point:
// storage, transport and content ask it instead of re-implementing ownership
// rules themselves.
package access
