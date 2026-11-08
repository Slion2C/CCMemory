package runnerengine

import (
	"encoding/json"
	"fmt"

	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions/lineage"
)

type preparedDeltaTask struct {
	manifest livesync.DeltaManifest
	publish  lineage.Request
	objects  []livesync.DependencyObject
	more     bool
}

// fitDeltaTask only chooses new work. Payload objects may span budget windows;
// the final immutable publish body cannot. No CAS call or task Save happens here.
func (l *LiveSync) fitDeltaTask(ledger livesync.Ledger, dec livesync.DeltaDecision, raw []byte, dependencies []preparedDeltaDependency, s lineage.State, c lineage.Copy, rebase bool, checkpoint string) (preparedDeltaTask, error) {
	request := l.liveRequest(s, c, lineage.KindDelta, "", nil, rebase, checkpoint)
	fenceMode := request.Live.FenceMode
	n := len(dependencies)
	for {
		if n == 0 && len(raw) == 0 {
			// A lone dependency is too large for any legal publish. There is no
			// smaller task to hand it to, so this is a fixed capacity limit
			// rather than an empty-delta planning error.
			probe := request
			minimum, err := livesync.NewDeltaManifestWithUpdates(ledger, dec, nil, []livesync.DependencyRef{dependencies[0].ref}, fenceOf(s), s.ID, c.ID)
			if err == nil {
				var bytes []byte
				if bytes, err = json.Marshal(minimum); err == nil {
					probe.Live = lineage.NewLivePublish(lineage.KindDelta, minimum.BatchID, bytes, rebase, checkpoint)
					probe.Live.FenceMode = fenceMode
					var probeWire []byte
					if probeWire, err = json.Marshal(probe); err == nil {
						return preparedDeltaTask{}, &livesync.BudgetCapacityError{Requested: int64(len(probeWire)), Limit: l.budgetMax}
					}
				}
			}
			return preparedDeltaTask{}, fmt.Errorf("delta dependency exceeds Hub request limits")
		}
		refs := make([]livesync.DependencyRef, n)
		objects := make([]livesync.DependencyObject, n)
		for i := range refs {
			refs[i], objects[i] = dependencies[i].ref, dependencies[i].object
		}
		manifest, err := livesync.NewDeltaManifestWithUpdates(ledger, dec, raw, refs, fenceOf(s), s.ID, c.ID)
		if err != nil {
			return preparedDeltaTask{}, err
		}
		bytes, err := json.Marshal(manifest)
		if err != nil {
			return preparedDeltaTask{}, err
		}
		request.Live = lineage.NewLivePublish(lineage.KindDelta, manifest.BatchID, bytes, rebase, checkpoint)
		request.Live.FenceMode = fenceMode
		wire, err := json.Marshal(request)
		if err != nil {
			return preparedDeltaTask{}, err
		}
		if int64(len(bytes)) <= maxLiveRequestBytes && int64(len(wire)) <= min(l.budgetMax, maxLiveRequestBytes) {
			return preparedDeltaTask{manifest: manifest, publish: request, objects: objects, more: n < len(dependencies)}, nil
		}
		if n > 1 {
			n /= 2
			continue
		}
		if n == 1 && len(raw) > 0 {
			// Native records remain complete; dependencies can follow in an
			// independent From == To task. They are not silently dropped.
			n = 0
			continue
		}
		if int64(len(wire)) > l.budgetMax {
			return preparedDeltaTask{}, &livesync.BudgetCapacityError{Requested: int64(len(wire)), Limit: l.budgetMax}
		}
		return preparedDeltaTask{}, fmt.Errorf("delta publish exceeds Hub request limits")
	}
}
