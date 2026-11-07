package livesync

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"agentrepo/internal/platform/atomicfile"
)

// FlowID names a leaf in the equal-lineage, equal-channel service hierarchy.
type FlowID struct {
	Lineage string `json:"lineage"`
	Channel string `json:"channel"`
}

func (f FlowID) empty() bool { return f == (FlowID{}) }
func (f FlowID) valid() bool {
	return f.Lineage != "" && f.Channel != "" && len(f.Lineage) <= 8192 && len(f.Channel) <= 128 && !strings.ContainsRune(f.Lineage+f.Channel, 0)
}
func (f FlowID) key() string { return f.Lineage + "\x00" + f.Channel }

type egressRoot struct {
	Service     uint64 `json:"service"`
	Floor       uint64 `json:"floor"`
	Active      bool   `json:"active"`
	LastChannel string `json:"lastChannel,omitempty"`
}
type egressLeaf struct {
	Flow    FlowID `json:"flow"`
	Service uint64 `json:"service"`
	Active  bool   `json:"active"`
}
type egressProtection struct {
	Flow FlowID `json:"flow"`
	Need int64  `json:"need"`
}
type egressState struct {
	Version     int                   `json:"version"`
	WindowStart time.Time             `json:"windowStart"`
	Used        int64                 `json:"used"`
	RootFloor   uint64                `json:"rootFloor"`
	Roots       map[string]egressRoot `json:"roots"`
	Flows       map[string]egressLeaf `json:"flows"`
	Last        FlowID                `json:"last"`
	Protected   *egressProtection     `json:"protected,omitempty"`
}

// EgressStore commits hard usage and hierarchical service in ONE atomic file.
// Callers serialize access (the live worker owns it). The legacy scheduler is
// read once on migration, never modified or deleted. There are no share grants.
type EgressStore struct{ Path, LegacySchedulerPath string }

var egressWriteFile = atomicfile.Write

func freshEgress() egressState {
	return egressState{Version: 2, Roots: map[string]egressRoot{}, Flows: map[string]egressLeaf{}}
}
func (s EgressStore) load() (egressState, []byte, error) {
	st := freshEgress()
	raw, err := os.ReadFile(s.Path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return st, nil, err
	}
	if err == nil {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return st, nil, errors.New("egress record must be an object")
		}
		var header struct {
			Version int `json:"version"`
		}
		if err := json.Unmarshal(raw, &header); err != nil {
			return st, nil, fmt.Errorf("egress record corrupt: %w", err)
		}
		if header.Version != 0 && header.Version != 2 {
			return st, nil, errors.New("egress record version unsupported")
		}
		if err := json.Unmarshal(raw, &st); err != nil {
			return st, nil, fmt.Errorf("egress record corrupt: %w", err)
		}
		if st.Used < 0 || (st.WindowStart.IsZero() && st.Used != 0) {
			return st, nil, errors.New("egress budget state invalid")
		}
		if header.Version == 2 {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil {
				return st, nil, err
			}
			for _, key := range []string{"windowStart", "used", "roots", "flows"} {
				if value, ok := fields[key]; !ok || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
					return st, nil, errors.New("egress required field missing")
				}
			}
			return st, raw, st.validate()
		}
	}
	st.Version = 2
	if st.Roots == nil {
		st.Roots = map[string]egressRoot{}
	}
	if st.Flows == nil {
		st.Flows = map[string]egressLeaf{}
	}
	if s.LegacySchedulerPath != "" {
		legacy, e := os.ReadFile(s.LegacySchedulerPath)
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			return st, nil, e
		}
		if e == nil {
			var old struct {
				Version     int                                `json:"version"`
				WindowStart time.Time                          `json:"windowStart"`
				WindowSeq   uint64                             `json:"windowSeq"`
				Last        *struct{ Lineage, Channel string } `json:"last"`
				Flows       []struct {
					Lineage, Channel string
					Deficit          int64  `json:"deficit"`
					GrantSeq         uint64 `json:"grantSeq"`
				} `json:"flows"`
			}
			if e := json.Unmarshal(legacy, &old); e != nil {
				return st, nil, fmt.Errorf("legacy scheduler corrupt: %w", e)
			}
			if old.Version != 1 || (old.WindowSeq == 0) != old.WindowStart.IsZero() {
				return st, nil, errors.New("legacy scheduler window/version invalid")
			}
			if old.Last != nil {
				st.Last = FlowID{old.Last.Lineage, old.Last.Channel}
				if !st.Last.valid() {
					return st, nil, errors.New("legacy last flow invalid")
				}
			}
			seen := map[string]bool{}
			for _, f := range old.Flows {
				id := FlowID{f.Lineage, f.Channel}
				if !id.valid() || seen[id.key()] || f.GrantSeq > old.WindowSeq || f.Deficit < math.MinInt64/2 {
					return st, nil, errors.New("legacy scheduler flow invalid")
				}
				seen[id.key()] = true
				var debt uint64
				if f.Deficit < 0 {
					debt = uint64(-f.Deficit)
				}
				root := st.Roots[id.Lineage]
				if math.MaxUint64-root.Service < debt {
					return st, nil, errors.New("legacy scheduler debt overflow")
				}
				root.Service += debt
				st.Roots[id.Lineage] = root
				st.Flows[id.key()] = egressLeaf{Flow: id, Service: debt}
			}
		}
	}
	return st, raw, st.validate()
}
func (st egressState) validate() error {
	if st.Version != 2 || st.Used < 0 || (st.WindowStart.IsZero() && st.Used != 0) || st.Roots == nil || st.Flows == nil {
		return errors.New("egress state invalid")
	}
	if !st.Last.empty() && !st.Last.valid() {
		return errors.New("egress last flow invalid")
	}
	for key, f := range st.Flows {
		if !f.Flow.valid() || f.Flow.key() != key {
			return errors.New("egress flow key invalid")
		}
		if _, ok := st.Roots[f.Flow.Lineage]; !ok {
			return errors.New("egress flow root missing")
		}
	}
	for id := range st.Roots {
		if id == "" || strings.ContainsRune(id, 0) || len(id) > 8192 {
			return errors.New("egress root invalid")
		}
	}
	if p := st.Protected; p != nil && (!p.Flow.valid() || p.Need <= 0) {
		return errors.New("egress protected request invalid")
	}
	return nil
}
func (s EgressStore) save(st egressState, before []byte) error {
	if err := st.validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if bytes.Equal(raw, before) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0700); err != nil {
		return err
	}
	return egressWriteFile(s.Path, raw)
}
func egressParams(n, max int64, window time.Duration) error {
	if n < 0 || max < 0 || window <= 0 {
		return errors.New("invalid budget parameters: request and limit must be nonnegative and window must be positive")
	}
	if n > max {
		return &BudgetCapacityError{Requested: n, Limit: max}
	}
	return nil
}
func (st *egressState) roll(now time.Time, window time.Duration) {
	if st.WindowStart.IsZero() || now.Sub(st.WindowStart) >= window {
		st.WindowStart = now
		st.Used = 0
	}
}
func (st *egressState) ensure(id FlowID) {
	if _, ok := st.Roots[id.Lineage]; !ok {
		st.Roots[id.Lineage] = egressRoot{Service: st.RootFloor}
	}
	if _, ok := st.Flows[id.key()]; !ok {
		st.Flows[id.key()] = egressLeaf{Flow: id, Service: st.Roots[id.Lineage].Floor}
	}
}

// Select returns the least-served ready root, then leaf, with charged-only
// tie rotation. A refused legal packet keeps priority until sent or no longer
// ready. Joining flows start at the active waterline, retaining ahead service.
func (s EgressStore) Select(now time.Time, max int64, window time.Duration, ready []FlowID) (FlowID, bool, error) {
	if err := egressParams(0, max, window); err != nil {
		return FlowID{}, false, err
	}
	st, before, err := s.load()
	if err != nil {
		return FlowID{}, false, err
	}
	st.roll(now, window)
	set := map[string]FlowID{}
	roots := map[string]bool{}
	for _, id := range ready {
		if !id.valid() {
			return FlowID{}, false, errors.New("invalid ready flow")
		}
		set[id.key()] = id
		roots[id.Lineage] = true
		st.ensure(id)
	}
	// Compute the floor from continuing roots, not newly joined zero counters.
	floor := st.RootFloor
	have := false
	for id, r := range st.Roots {
		if r.Active && roots[id] {
			if !have || r.Service < floor {
				floor = r.Service
			}
			have = true
		}
	}
	if floor > st.RootFloor {
		st.RootFloor = floor
	}
	for id, r := range st.Roots {
		active := roots[id]
		if active && !r.Active && r.Service < st.RootFloor {
			r.Service = st.RootFloor
		}
		r.Active = active
		st.Roots[id] = r
	}
	for root, r := range st.Roots {
		floor := r.Floor
		have := false
		for key, f := range st.Flows {
			if f.Flow.Lineage == root && f.Active {
				if _, ok := set[key]; ok {
					if !have || f.Service < floor {
						floor = f.Service
					}
					have = true
				}
			}
		}
		if floor > r.Floor {
			r.Floor = floor
		}
		st.Roots[root] = r
	}
	for key, f := range st.Flows {
		_, active := set[key]
		if active && !f.Active && f.Service < st.Roots[f.Flow.Lineage].Floor {
			f.Service = st.Roots[f.Flow.Lineage].Floor
		}
		f.Active = active
		st.Flows[key] = f
	}
	if p := st.Protected; p != nil {
		if _, ok := set[p.Flow.key()]; ok {
			if err := s.save(st, before); err != nil {
				return FlowID{}, false, err
			}
			return p.Flow, true, nil
		}
		st.Protected = nil
	}
	if len(set) == 0 {
		return FlowID{}, false, s.save(st, before)
	}
	var candidates []string
	var smallest uint64
	first := true
	for id := range roots {
		v := st.Roots[id].Service
		if first || v < smallest {
			smallest = v
			candidates = []string{id}
			first = false
		} else if v == smallest {
			candidates = append(candidates, id)
		}
	}
	sort.Strings(candidates)
	root := rotateEgress(candidates, st.Last.Lineage)
	var channels []string
	first = true
	for _, id := range set {
		if id.Lineage != root {
			continue
		}
		v := st.Flows[id.key()].Service
		if first || v < smallest {
			smallest = v
			channels = []string{id.Channel}
			first = false
		} else if v == smallest {
			channels = append(channels, id.Channel)
		}
	}
	sort.Strings(channels)
	chosen := FlowID{root, rotateEgress(channels, st.Roots[root].LastChannel)}
	if err := s.save(st, before); err != nil {
		return FlowID{}, false, err
	}
	return chosen, true, nil
}
func rotateEgress(sorted []string, last string) string {
	for _, x := range sorted {
		if x > last {
			return x
		}
	}
	return sorted[0]
}

// Reserve is the only authority for a send. The hard usage and both service
// increments are committed together, including retries whose ACK may be lost.
func (s EgressStore) Reserve(now time.Time, n, max int64, window time.Duration, flow FlowID) (bool, error) {
	if err := egressParams(n, max, window); err != nil {
		return false, err
	}
	if !flow.empty() && !flow.valid() {
		return false, errors.New("invalid reservation flow")
	}
	st, before, err := s.load()
	if err != nil {
		return false, err
	}
	st.roll(now, window)
	if p := st.Protected; p != nil && p.Need <= max && flow != p.Flow {
		return false, s.save(st, before)
	}
	if st.Used > max || n > max-st.Used {
		if !flow.empty() && n > 0 && st.Protected == nil {
			st.Protected = &egressProtection{Flow: flow, Need: n}
		}
		return false, s.save(st, before)
	}
	if !flow.empty() && n > 0 {
		st.ensure(flow)
		r := st.Roots[flow.Lineage]
		f := st.Flows[flow.key()]
		if math.MaxUint64-r.Service < uint64(n) {
			shift := st.RootFloor
			if shift == 0 {
				return false, errors.New("egress root service overflow")
			}
			for id, v := range st.Roots {
				v.Service = subEgress(v.Service, shift)
				st.Roots[id] = v
			}
			st.RootFloor = 0
			r = st.Roots[flow.Lineage]
		}
		if math.MaxUint64-f.Service < uint64(n) {
			shift := r.Floor
			if shift == 0 {
				return false, errors.New("egress leaf service overflow")
			}
			for key, v := range st.Flows {
				if v.Flow.Lineage == flow.Lineage {
					v.Service = subEgress(v.Service, shift)
					st.Flows[key] = v
				}
			}
			r.Floor = 0
			f = st.Flows[flow.key()]
		}
		if math.MaxUint64-r.Service < uint64(n) || math.MaxUint64-f.Service < uint64(n) {
			return false, errors.New("egress service overflow")
		}
		r.Service += uint64(n)
		r.LastChannel = flow.Channel
		f.Service += uint64(n)
		st.Roots[flow.Lineage], st.Flows[flow.key()] = r, f
		st.Last = flow
	}
	st.Used += n
	if st.Protected != nil && st.Protected.Flow == flow {
		st.Protected = nil
	}
	if err := s.save(st, before); err != nil {
		return false, err
	}
	return true, nil
}
func subEgress(v, by uint64) uint64 {
	if v < by {
		return 0
	}
	return v - by
}
