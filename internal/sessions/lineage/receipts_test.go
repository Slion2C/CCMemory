package lineage

import "testing"

// TestIssuedClaimsAreBounded pins the P1-7 bound: the active lease claim and the
// newest grants survive; stale grants are dropped so the JSON blob cannot grow
// with every renewal for the lifetime of a session.
func TestIssuedClaimsAreBounded(t *testing.T) {
	state := State{IssuedClaims: map[string]Claim{}}
	for i := 1; i <= maxIssuedClaims*3; i++ {
		claim := Claim{LeaseID: "lease-" + itoa(i), Epoch: int64(i), Runtime: Runtime{DeviceID: "dev-a"}}
		state.IssuedClaims[claim.LeaseID] = claim
	}
	active := Claim{LeaseID: "lease-active", Epoch: 7, Runtime: Runtime{DeviceID: "dev-a"}}
	state.Epoch = 7
	state.IssuedClaims[active.LeaseID] = active
	state.Lease = &Lease{Claim: active}
	pruneIssuedClaims(&state)
	if len(state.IssuedClaims) != maxIssuedClaims {
		t.Fatalf("issued claims = %d, want the bound %d", len(state.IssuedClaims), maxIssuedClaims)
	}
	if _, ok := state.IssuedClaims[active.LeaseID]; !ok {
		t.Fatal("the active lease claim was pruned")
	}
	newest := "lease-" + itoa(maxIssuedClaims*3)
	if _, ok := state.IssuedClaims[newest]; !ok {
		t.Fatalf("the newest grant %q was pruned", newest)
	}
	if _, ok := state.IssuedClaims["lease-1"]; ok {
		t.Fatal("the oldest grant survived the bound")
	}
	// A state already within the bound is untouched.
	small := State{IssuedClaims: map[string]Claim{"lease-active": active}, Lease: &Lease{Claim: active}}
	pruneIssuedClaims(&small)
	if len(small.IssuedClaims) != 1 {
		t.Fatal("prune changed a state already inside the bound")
	}
}
