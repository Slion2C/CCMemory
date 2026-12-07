// Package fileidentity resolves a stable identity for a file or directory, so
// two paths can be compared for sameness even when one is a symlink, a junction
// or a different casing. Windows uses the volume and file index; other systems
// use device and inode.
package fileidentity
