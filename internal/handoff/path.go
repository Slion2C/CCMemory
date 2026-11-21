package handoff

// MaxHandoffPathBytes bounds a handoff target path. It is the portable Windows
// path budget and is far above Unix path limits; it deliberately matches the
// length the Hub accepts when an administrator creates a handoff, so a path that
// can be requested can also be bound by the target device.
const MaxHandoffPathBytes = 4096

// ValidPath accepts a target filesystem path: non-empty, bounded, and free of
// NUL and other control characters. Identity-shaped ValidText also allows
// slashes and is capped at 256 bytes, which is too small for real workspace
// paths; handoff CWD fields use this rule instead.
func ValidPath(value string, max int) bool {
	return value != "" && len(value) <= max && !HasControl(value)
}
