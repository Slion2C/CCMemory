package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// executionView projects one committed state for the compatibility API. The
// in-memory clock/runtime fences are applied, but the migrated state is written
// back only when the fences actually changed a stored field: a read view must not
// rewrite every lineage row it projects.
func (t *protocolTx) executionView(state lineage.State) (sessions.ExecutionView, error) {
	before, err := lineage.StateStorageKey(state)
	if err != nil {
		return sessions.ExecutionView{}, err
	}
	if err := lineage.Expire(t, &state, time.Now().UTC()); err != nil {
		return sessions.ExecutionView{}, err
	}
	after, err := lineage.StateStorageKey(state)
	if err != nil {
		return sessions.ExecutionView{}, err
	}
	if after != before {
		if err := t.PutState(state); err != nil {
			return sessions.ExecutionView{}, err
		}
	}
	return t.projectExecutionView(state)
}

// executionViewReadOnly projects a state read on the reader pool. It applies the
// same fences in memory and never writes, so a read-only transaction remains
// read-only.
func (t *protocolTx) executionViewReadOnly(state lineage.State) (sessions.ExecutionView, error) {
	if err := lineage.Expire(t, &state, time.Now().UTC()); err != nil {
		return sessions.ExecutionView{}, err
	}
	return t.projectExecutionView(state)
}

func (t *protocolTx) projectExecutionView(state lineage.State) (sessions.ExecutionView, error) {
	var journal string
	err := t.tx.QueryRowContext(t.ctx, `SELECT progress_json FROM execution_operation_journal WHERE lineage_id=?`, state.ID).Scan(&journal)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return sessions.ExecutionView{}, err
	}
	return executionView(state, []byte(journal), t.Copy)
}

func fenceHistory(ctx context.Context, tx *sql.Tx, device, native string, claim *sessions.RunClaim) error {
	runtime, err := (&protocolTx{ctx: ctx, tx: tx}).Runtime(device)
	if err == nil && runtime.Generation > 0 {
		return sessions.ErrExecutionFenced
	}
	if err != nil && !errors.Is(err, lineage.ErrMissing) {
		return err
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM protocol_copies WHERE device_id=? AND native_key=? AND lineage_id<>''`, device, native).Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		if claim != nil {
			return sessions.ErrExecutionFenced
		}
		return nil
	}
	if claim == nil || claim.DeviceID != device {
		return sessions.ErrExecutionFenced
	}
	t := &protocolTx{ctx: ctx, tx: tx}
	s, err := t.State(claim.SessionKey)
	if err != nil {
		return sessions.ErrExecutionFenced
	}
	if run := s.Runs[claim.RunID]; run.Runtime.Generation > 0 {
		return sessions.ErrExecutionFenced
	}
	e, err := t.executionView(s)
	if err != nil {
		return err
	}
	if s.Lease != nil {
		if s.Lease.RunID != claim.RunID || s.Lease.Epoch != claim.OwnerVersion || s.Lease.Runtime.ID != claim.RuntimeID {
			return sessions.ErrExecutionFenced
		}
	}
	return e.Fence(*claim, true)
}

func (s *Store) ReadExecution(ctx context.Context, key string) (sessions.ExecutionView, error) {
	var out sessions.ExecutionView
	err := s.ProtocolReadTransaction(ctx, func(tx lineage.ReadTransaction) error {
		t := tx.(*protocolTx)
		state, err := t.State(key)
		if errors.Is(err, lineage.ErrMissing) {
			return sessions.ErrExecutionMissing
		}
		if err != nil {
			return err
		}
		out, err = t.executionViewReadOnly(state)
		return err
	})
	return out, err
}

func (s *Store) ListExecutions(ctx context.Context) ([]sessions.ExecutionView, error) {
	out := []sessions.ExecutionView{}
	err := s.ProtocolReadTransaction(ctx, func(tx lineage.ReadTransaction) error {
		t := tx.(*protocolTx)
		rows, err := t.tx.QueryContext(t.ctx, `SELECT state_json FROM protocol_lineages ORDER BY lineage_id`)
		if err != nil {
			return err
		}
		// Close the cursor before resolving proofs: opening a second statement on
		// the same read connection while a cursor is live is not portable.
		var raws []string
		for rows.Next() {
			var raw string
			if err = rows.Scan(&raw); err != nil {
				rows.Close()
				return err
			}
			raws = append(raws, raw)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, raw := range raws {
			var state lineage.State
			if err = json.Unmarshal([]byte(raw), &state); err != nil {
				return err
			}
			if err = t.applyRecovery(&state); err != nil {
				return err
			}
			e, err := t.executionViewReadOnly(state)
			if err != nil {
				return err
			}
			out = append(out, e)
		}
		return nil
	})
	return out, err
}

// VerifyControl is the read-only twin of Control. It projects the committed
// execution view on the reader pool, applies the same clock/runtime fences in
// memory, and runs the control predicate. It never opens a writer transaction,
// so a caller can keep a Hub-to-Runner network write outside SQLite: the
// per-keystroke Hub terminal path must not hold the global write lock while a
// slow peer stalls a websocket write.
func (s *Store) VerifyControl(ctx context.Context, key string, q sessions.ExecutionRequest) error {
	if key == "" || len(key) > 256 {
		return sessions.ErrExecutionConflict
	}
	db := s.read
	if db == nil {
		db = s.write
	}
	if db == nil {
		return sql.ErrConnDone
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	t := &protocolTx{ctx: ctx, tx: tx, recoveryEnabled: s.recoveryEnabled.Load(), recoveryNow: time.Now().UTC()}
	state, err := t.State(key)
	if errors.Is(err, lineage.ErrMissing) {
		return sessions.ErrExecutionMissing
	}
	if err != nil {
		return err
	}
	// The write path applies the clock/runtime fences before projecting. Do the
	// same in memory, without writing the migrated state back.
	if err = lineage.Expire(t, &state, time.Now().UTC()); err != nil {
		return err
	}
	var journal string
	err = tx.QueryRowContext(ctx, `SELECT progress_json FROM execution_operation_journal WHERE lineage_id=?`, state.ID).Scan(&journal)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	view, err := executionView(state, []byte(journal), t.Copy)
	if err != nil {
		return err
	}
	return view.CheckControl(q)
}

// ChangeExecution adapts the old presentation reducer to canonical facts.
// Only operation progress is stored separately; there is no second Run store.
func (s *Store) ChangeExecution(ctx context.Context, key string, change func(*sessions.ExecutionView) error) (sessions.ExecutionView, error) {
	var out sessions.ExecutionView
	err := s.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		t := tx.(*protocolTx)
		state, err := t.State(key)
		if errors.Is(err, lineage.ErrMissing) {
			state = lineage.State{ID: key, HistoryHead: lineage.EmptyHead()}
		} else if err != nil {
			return err
		}
		if err := lineage.Expire(t, &state, time.Now().UTC()); err != nil {
			return err
		}
		previous, err := t.executionView(state)
		if err != nil {
			return err
		}
		// A deep copy keeps pre-transition evidence independent of the reducer.
		raw, err := json.Marshal(previous)
		if err != nil {
			return err
		}
		if err = json.Unmarshal(raw, &out); err != nil {
			return err
		}
		if err = change(&out); err != nil {
			return err
		}
		for _, h := range out.Handoffs {
			if h.Evidence == nil || previous.Handoffs[h.ID].Evidence != nil {
				continue
			}
			r, p := out.Runs[h.SourceRun], h.Evidence
			var offset int64
			var head string
			err = t.tx.QueryRowContext(t.ctx, `SELECT committed_offset,file_head_hash FROM session_sync_cursors WHERE device_id=? AND session_key=?`, r.DeviceID, r.NativeKey).Scan(&offset, &head)
			if err != nil || offset != p.HistoryOffset || head != p.HistoryHead {
				return sessions.ErrExecutionConflict
			}
		}
		next, copies, journal, err := normalizeExecution(out, state)
		if err != nil {
			return err
		}
		// Resolve imported view references to registered physical copies and
		// current runtime generations, without duplicating those identities.
		registered, err := t.Copies()
		if err != nil {
			return err
		}
		for i, c := range copies {
			var match *lineage.Copy
			for _, known := range registered {
				if known.ID == c.ID && known.HomeID != "" {
					retiredHistory := known.LineageID == ""
					if retiredHistory {
						// A fork keeps historical Runs referring to their old copy ID.
						// Recovery may retain that reference, never reactivate its binding.
						for id, run := range next.Runs {
							if run.CopyID != c.ID {
								continue
							}
							previous := state.Runs[id]
							if previous.CopyID != c.ID || (run.State != "stopped" && run.State != "failed" && run.State != "not_started") {
								retiredHistory = false
								break
							}
						}
					}
					if known.DeviceID != c.DeviceID || known.NativeKey != c.NativeKey || (known.LineageID != key && !retiredHistory) {
						return lineage.ErrConflict
					}
					v := known
					match = &v
					break
				}
			}
			if match == nil {
				for _, known := range registered {
					if known.LineageID == key && known.DeviceID == c.DeviceID && known.NativeKey == c.NativeKey && known.HomeID != "" {
						if match != nil {
							return lineage.ErrConflict
						}
						v := known
						match = &v
					}
				}
			}
			if match != nil {
				for id, r := range next.Runs {
					if r.CopyID == c.ID {
						r.CopyID = match.ID
						next.Runs[id] = r
					}
				}
				copies[i] = *match
			}
		}
		for id, r := range next.Runs {
			rt, err := t.Runtime(r.Runtime.DeviceID)
			if err == nil && rt.ID == r.Runtime.ID && (state.Runs[id].ID == "" || r.State == "pending") {
				r.Runtime = rt
				next.Runs[id] = r
			} else if err != nil && !errors.Is(err, lineage.ErrMissing) {
				return err
			}
		}
		if r := next.Runs[next.CurrentRun]; r.State == "starting" && r.Runtime.Generation > 0 && (state.CurrentRun != r.ID || state.Runs[r.ID].ID == "") {
			if state.Reservation != nil {
				return lineage.ErrConflict
			}
			for _, old := range state.Runs {
				if old.State == "stop_unknown" {
					return lineage.ErrRecoveryConfirmation
				}
			}
			if state.Lease != nil && (state.Lease.Mode != "observed" || state.Lease.Runtime != r.Runtime || state.Lease.CopyID != r.CopyID || !time.Now().Before(state.Lease.ExpiresAt)) {
				return lineage.ErrFenced
			}
			// An application start request creates a primitive reservation, never
			// a lease. The Runner must confirm acquisition before activation.
			next.Epoch = state.Epoch
			r.Epoch = 0
			next.Runs[r.ID] = r
			checkpoint := ""
			if source := state.Runs[state.CurrentRun]; source.Evidence != nil {
				checkpoint = source.Evidence.CheckpointID
			}
			if state.Lease == nil && state.HistoryHead != lineage.EmptyHead() {
				cp, ok := state.Checkpoints[checkpoint]
				// A start intent has not chosen its final physical copy yet, so it may rely on a
				// proof for the current runtime with any signed registered copy. Reserve and
				// activate re-check the exact copy before any execution authority is issued.
				if !ok || cp.Archived || !state.CanRecoverRuntime(cp, r.Runtime) || cp.CoversThrough != state.HistoryHead {
					if out.Transfer != nil {
						return lineage.ErrCheckpointLag
					}
					// A local start is an intent until its Runner re-reads the
					// physical copy and obtains an observed lease at this head.
					r.State = "pending"
					next.Runs[r.ID] = r
				}
			}
			for _, c := range copies {
				if c.ID == r.CopyID && c.HomeID == "" {
					return lineage.ErrUnsupported
				}
			}
			if r.State == "starting" {
				next.Reservation = &lineage.Reservation{ID: "start-" + r.ID, RunID: r.ID, Runtime: r.Runtime, CopyID: r.CopyID, ExpectedHead: state.HistoryHead, CheckpointID: checkpoint, ExpiresAt: time.Now().UTC().Add(time.Minute)}
				if state.Lease != nil && state.Lease.Mode == "observed" && state.Lease.Runtime == r.Runtime && state.Lease.CopyID == r.CopyID {
					claim := state.Lease.Claim
					next.Reservation.Observed = &claim
				}
			}
		}
		if err = t.PutState(next); err != nil {
			return err
		}
		for _, c := range copies {
			var other string
			err = sql.ErrNoRows
			if c.HomeID == "" {
				err = t.tx.QueryRowContext(t.ctx, `SELECT lineage_id FROM protocol_copies WHERE native_key=? AND lineage_id<>'' AND lineage_id<>? LIMIT 1`, c.NativeKey, key).Scan(&other)
			}
			if err == nil {
				return sessions.ErrExecutionConflict
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			old, err := t.Copy(c.ID)
			if err == nil {
				if old.LineageID != c.LineageID {
					return sessions.ErrExecutionConflict
				}
				c = old
			} else if !errors.Is(err, lineage.ErrMissing) {
				return err
			}
			if err = t.PutCopy(c); err != nil {
				return err
			}
		}
		reserve := func(kind, id string) error {
			var old string
			err := t.tx.QueryRowContext(t.ctx, `SELECT lineage_id FROM protocol_entity_ids WHERE kind=? AND id=?`, kind, id).Scan(&old)
			if err == nil && old != key {
				return sessions.ErrExecutionConflict
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			_, err = t.tx.ExecContext(t.ctx, `INSERT OR IGNORE INTO protocol_entity_ids(kind,id,lineage_id) VALUES(?,?,?)`, kind, id, key)
			return err
		}
		for id := range next.Runs {
			if err = reserve("run", id); err != nil {
				return err
			}
		}
		for id := range out.Handoffs {
			if err = reserve("operation", id); err != nil {
				return err
			}
		}
		if out.Transfer != nil {
			if err = reserve("operation", out.Transfer.ID); err != nil {
				return err
			}
		}
		_, err = t.tx.ExecContext(t.ctx, `INSERT INTO execution_operation_journal(lineage_id,progress_json) VALUES(?,?) ON CONFLICT(lineage_id) DO UPDATE SET progress_json=excluded.progress_json`, key, string(journal))
		if err != nil {
			return err
		}
		out, err = t.executionView(next)
		return err
	})
	return out, err
}
