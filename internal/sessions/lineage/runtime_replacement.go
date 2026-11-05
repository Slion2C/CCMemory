package lineage

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"time"
)

const replacementDuration = 2 * time.Minute

func replacementImpacts(states []State, runtime Runtime) []RuntimeReplacementImpact {
	out := []RuntimeReplacementImpact{}
	for _, state := range states {
		runs := []string{}
		for id, run := range state.Runs {
			if run.Runtime == runtime && run.State != "stopped" && run.State != "not_started" {
				runs = append(runs, id)
			}
		}
		affected := len(runs) > 0 || (state.Lease != nil && state.Lease.Runtime == runtime) || (state.Reservation != nil && state.Reservation.Runtime == runtime)
		if affected {
			sort.Strings(runs)
			out = append(out, RuntimeReplacementImpact{LineageID: state.ID, RepoKey: state.RepoKey, Title: state.Title, RunIDs: runs})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LineageID < out[j].LineageID })
	return out
}

func replacementVisible(c Caller, r RuntimeReplacement, impacts []RuntimeReplacementImpact) bool {
	if c.DeviceID != "" {
		return c.DeviceID == r.OldRuntime.DeviceID
	}
	if !c.Admin {
		return false
	}
	for _, impact := range impacts {
		scoped := c
		scoped.Admin = false
		if !allowed(scoped, impact.RepoKey) {
			return false
		}
	}
	return true
}

func (s *Service) replacementAction(ctx context.Context, c Caller, q Request) (Result, error) {
	if q.Replacement == nil || q.Replace {
		return Result{}, ErrConflict
	}
	if q.RequestHash != "" && q.RequestHash != HashRequest(q) {
		return Result{}, ErrConflict
	}
	input := *q.Replacement
	if input.ExpiresAt != (time.Time{}) || input.UsedAt != nil || len(input.Affected) > 0 {
		return Result{}, ErrConflict
	}
	if q.Action == "runtime.replacement.request" {
		if c.DeviceID == "" || c.DeviceID != input.OldRuntime.DeviceID || c.DeviceID != input.NewRuntime.DeviceID || c.Admin {
			return Result{}, ErrForbidden
		}
	} else if !c.Admin || c.DeviceID != "" {
		return Result{}, ErrForbidden
	}
	var result Result
	err := s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		now := s.now().UTC()
		old, err := tx.Runtime(input.OldRuntime.DeviceID)
		if err != nil {
			return err
		}
		states, err := tx.States()
		if err != nil {
			return err
		}
		if q.Action == "runtime.replacement.request" {
			if input.ID != "" || input.OldRuntime != old || old.ID == "" || input.NewRuntime.ID == old.ID || input.NewRuntime.Generation != old.Generation || !validID(input.NewRuntime.ID) || !validID(input.NewRuntime.MachineID) {
				return ErrConflict
			}
			pending, err := tx.Replacements(c.DeviceID, now)
			if err != nil {
				return err
			}
			for _, r := range pending {
				if r.OldRuntime == input.OldRuntime && r.NewRuntime == input.NewRuntime && r.UsedAt == nil {
					currentImpacts := replacementImpacts(states, old)
					if !reflect.DeepEqual(r.Affected, currentImpacts) {
						continue
					}
					result.Replacement = &r
					return nil
				}
			}
			if len(pending) >= 64 {
				return ErrConflict
			}
			input.ID = newID()
			input.ExpiresAt = now.Add(replacementDuration)
			input.Affected = replacementImpacts(states, old)
			if err = tx.PutReplacement(input); err != nil {
				return err
			}
			result.Replacement = &input
			return nil
		}
		if !validID(input.ID) {
			return ErrConflict
		}
		stored, err := tx.Replacement(input.ID)
		if err != nil {
			return err
		}
		if stored.OldRuntime != input.OldRuntime || stored.NewRuntime != input.NewRuntime {
			return ErrConflict
		}
		impacts := replacementImpacts(states, stored.OldRuntime)
		if !replacementVisible(c, stored, stored.Affected) || !replacementVisible(c, stored, impacts) {
			return ErrForbidden
		}
		if stored.UsedAt != nil {
			expected := stored.NewRuntime
			expected.Generation++
			if old != expected {
				return ErrFenced
			}
			result = Result{Runtime: &old, Replacement: &stored}
			return nil
		}
		if !now.Before(stored.ExpiresAt) || old != stored.OldRuntime || !reflect.DeepEqual(stored.Affected, impacts) {
			return ErrConflict
		}
		// Only this challenge-confirm path can call the private replacement primitive.
		replaced, err := registerRuntime(tx, c, Request{Runtime: stored.NewRuntime, Replace: true})
		if err != nil {
			return err
		}
		for _, state := range states {
			if err = Expire(tx, &state, now); err != nil {
				return err
			}
			if err = tx.PutState(state); err != nil {
				return err
			}
		}
		stored.UsedAt = &now
		stored.Affected = impacts
		if err = tx.PutReplacement(stored); err != nil {
			return err
		}
		replaced.Replacement = &stored
		result = replaced
		return nil
	})
	if errors.Is(err, ErrMissing) {
		return Result{}, ErrForbidden
	}
	return result, err
}
