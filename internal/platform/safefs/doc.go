// Package safefs holds the filesystem safety primitives shared by checkpoint
// capture, live baselines and native-state export. It freezes files without
// trusting mutable metadata, reads bounded metadata before allocating, and
// performs the lexical path containment checks used by staging and reclaim.
//
// The package never imports content, storage, transport or an Agent package:
// every limit is supplied by the caller.
package safefs
