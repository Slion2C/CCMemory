// Package content stores content-addressed objects: chunked uploads, SHA-256
// verification, atomic publication and reference counting. Whether a caller may
// read or write an object is decided by access, not here.
package content
