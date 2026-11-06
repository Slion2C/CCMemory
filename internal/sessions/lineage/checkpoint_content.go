package lineage

import (
	"errors"
	"reflect"
	"sort"
)

// ErrCheckpointReceipt means a success response did not confirm the exact
// checkpoint candidate. It is not a protocol conflict that discards pending work.
var ErrCheckpointReceipt = errors.New("checkpoint_receipt_mismatch")

// SameCheckpointContent compares the complete immutable checkpoint claim. Only
// Archived is ignored: it is derived by the Hub, not supplied as snapshot proof.
// Object order and duplicate references have no semantic effect. Code bindings
// (including nil versus present) and every other checkpoint field must match.
func SameCheckpointContent(a, b Checkpoint) bool {
	a.Archived, b.Archived = false, false
	a.Objects = checkpointObjectSet(a.Objects)
	b.Objects = checkpointObjectSet(b.Objects)
	return reflect.DeepEqual(a, b)
}

func checkpointObjectSet(objects []string) []string {
	if len(objects) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(objects))
	for _, object := range objects {
		seen[object] = true
	}
	out := make([]string, 0, len(seen))
	for object := range seen {
		out = append(out, object)
	}
	sort.Strings(out)
	return out
}
