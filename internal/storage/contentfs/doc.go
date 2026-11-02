// Package contentfs stores content-addressed objects, upload parts and temporary
// files below the data directory. Store implements content.Files using local
// filesystem operations and the shared atomic replacement policy.
//
// content owns upload validation, authorization, hashes and reference publication;
// this package owns file access and the objects/uploads directory layout.
package contentfs
