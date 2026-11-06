package lineage

import (
	"reflect"
	"testing"
)

func checkpointContentFixture() Checkpoint {
	return Checkpoint{
		ID: "snapshot", Manifest: "manifest", Objects: []string{"b", "a", "a"},
		NativeCut:      NativeCut{Offset: 10, Records: 1, Hash: "native", AdapterVersion: "adapter"},
		CoversThrough:  Head{Offset: 20, Records: 1, Hash: "history"},
		Claim:          Claim{LeaseID: "lease", Epoch: 1, CopyID: "copy", Runtime: Runtime{DeviceID: "device", ID: "runtime", Generation: 2, MachineID: "machine"}},
		Recoverability: "partial", CaptureMode: "live",
		Code: &CodeBinding{CheckpointID: "snapshot", SnapshotSHA: "snapshot-sha", TreeSHA: "tree", ManifestSHA256: "code-manifest", BundleSHA256: "bundle", SourceHEAD: "head", AdapterVersion: "code-adapter", ExcludeRules: "exclude"},
	}
}

func cloneCheckpointContent(c Checkpoint) Checkpoint {
	c.Objects = append([]string(nil), c.Objects...)
	if c.Code != nil {
		code := *c.Code
		c.Code = &code
	}
	return c
}

func TestSameCheckpointContentUsesObjectSetAndIgnoresOnlyArchived(t *testing.T) {
	a := checkpointContentFixture()
	original := cloneCheckpointContent(a)
	b := cloneCheckpointContent(a)
	b.Objects = []string{"a", "b"}
	b.Archived = true
	if !SameCheckpointContent(a, b) || !SameCheckpointContent(b, a) {
		t.Fatal("object set order/duplicates and server archive status must not change identity content")
	}
	if !reflect.DeepEqual(a, original) {
		t.Fatal("comparison mutated the caller's object list or code binding")
	}
	a.Objects, b.Objects = nil, []string{}
	if !SameCheckpointContent(a, b) {
		t.Fatal("empty and nil object sets are equivalent")
	}
}

func TestSameCheckpointContentChecksEveryProofField(t *testing.T) {
	changes := map[string]func(*Checkpoint){
		"id":                    func(c *Checkpoint) { c.ID += "x" },
		"manifest":              func(c *Checkpoint) { c.Manifest += "x" },
		"objects":               func(c *Checkpoint) { c.Objects = append(c.Objects, "new") },
		"native-offset":         func(c *Checkpoint) { c.NativeCut.Offset++ },
		"native-records":        func(c *Checkpoint) { c.NativeCut.Records++ },
		"native-hash":           func(c *Checkpoint) { c.NativeCut.Hash += "x" },
		"native-adapter":        func(c *Checkpoint) { c.NativeCut.AdapterVersion += "x" },
		"history-offset":        func(c *Checkpoint) { c.CoversThrough.Offset++ },
		"history-records":       func(c *Checkpoint) { c.CoversThrough.Records++ },
		"history-hash":          func(c *Checkpoint) { c.CoversThrough.Hash += "x" },
		"lease":                 func(c *Checkpoint) { c.Claim.LeaseID += "x" },
		"epoch":                 func(c *Checkpoint) { c.Claim.Epoch++ },
		"copy":                  func(c *Checkpoint) { c.Claim.CopyID += "x" },
		"runtime-id":            func(c *Checkpoint) { c.Claim.Runtime.ID += "x" },
		"runtime-device":        func(c *Checkpoint) { c.Claim.Runtime.DeviceID += "x" },
		"runtime-generation":    func(c *Checkpoint) { c.Claim.Runtime.Generation++ },
		"runtime-machine":       func(c *Checkpoint) { c.Claim.Runtime.MachineID += "x" },
		"recoverability":        func(c *Checkpoint) { c.Recoverability = "verified" },
		"stored-recoverability": func(c *Checkpoint) { c.StoredRecoverability = "verified" },
		"capture-mode":          func(c *Checkpoint) { c.CaptureMode = "quiesced" },
		"code-missing":          func(c *Checkpoint) { c.Code = nil },
	}
	base := checkpointContentFixture()
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			changed := cloneCheckpointContent(base)
			change(&changed)
			if SameCheckpointContent(base, changed) || SameCheckpointContent(changed, base) {
				t.Fatalf("content change %s was ignored", name)
			}
		})
	}
	// Bindings consist of strings today. Iterate all fields so additions cannot
	// accidentally remain untested while equality purports to cover all Code.
	codeType := reflect.TypeOf(*base.Code)
	for i := 0; i < codeType.NumField(); i++ {
		name := codeType.Field(i).Name
		t.Run("code-"+name, func(t *testing.T) {
			changed := cloneCheckpointContent(base)
			field := reflect.ValueOf(changed.Code).Elem().FieldByName(name)
			if field.Kind() != reflect.String {
				t.Fatalf("update the mutation fixture for Code.%s", name)
			}
			field.SetString(field.String() + "x")
			if SameCheckpointContent(base, changed) {
				t.Fatalf("Code.%s change was ignored", name)
			}
		})
	}
}
