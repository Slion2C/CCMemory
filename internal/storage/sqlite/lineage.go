package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

var _ lineage.Store = (*Store)(nil)
var _ lineage.ReadStore = (*Store)(nil)

type protocolTx struct {
	ctx context.Context
	tx  *sql.Tx
	// recoveryEnabled and recoveryNow are sampled once when the transaction opens. The flag comes
	// from Store.SetRecoveryVerificationEnabled; the clock orders evidence acceptance.
	recoveryEnabled bool
	recoveryNow     time.Time
}

func (s *Store) ProtocolTransaction(ctx context.Context, change func(lineage.Transaction) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.write == nil {
		return errors.New("数据库不可写")
	}
	if hook := protocolTransactionTestHook; hook != nil {
		hook(true)
		defer hook(false)
	}
	// The caller's cancellation must abort a wait for the single writer
	// connection: a request that already timed out must not queue behind other
	// writers and still run. Once the connection is admitted, the transaction is
	// opened from a detached context so the statements and commit are not
	// interrupted half-way by a cancellation that arrives after admission.
	conn, err := s.write.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	txCtx := context.WithoutCancel(ctx)
	tx, err := conn.BeginTx(txCtx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	p := &protocolTx{ctx: txCtx, tx: tx, recoveryEnabled: s.recoveryEnabled.Load(), recoveryNow: time.Now().UTC()}
	if err := change(p); err != nil {
		return err
	}
	return tx.Commit()
}

// ProtocolReadTransaction runs one pure read on the multi-reader pool. It never
// takes the global writer lock, so a slow snapshot read cannot stall protocol
// writes, and four reads can overlap. A Store without a reader pool falls back
// to the historical transaction; the callback only reads.
func (s *Store) ProtocolReadTransaction(ctx context.Context, change func(lineage.ReadTransaction) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.read == nil {
		if s.write == nil {
			return errors.New("数据库不可读")
		}
		return s.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
			return change(tx)
		})
	}
	// Same rule as the writer: cancellation aborts waiting for a reader
	// connection, while admitted reads finish so a cancelled modernc SELECT
	// cannot leak its Windows file handle.
	conn, err := s.read.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	txCtx := context.WithoutCancel(ctx)
	tx, err := conn.BeginTx(txCtx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	p := &protocolTx{ctx: txCtx, tx: tx, recoveryEnabled: s.recoveryEnabled.Load(), recoveryNow: time.Now().UTC()}
	if err := change(p); err != nil {
		return err
	}
	return tx.Commit()
}

// protocolTransactionTestHook is nil in production. Package tests use it to
// observe whether a writer transaction is active, proving that verification and
// pure reads run outside the write lock.
var protocolTransactionTestHook func(active bool)

// RecoveryTransaction opens the same protocol transaction and exposes the
// explicit recovery extension. The type assertion lives here, in the adapter,
// not in every recovery caller.
func (s *Store) RecoveryTransaction(ctx context.Context, change func(lineage.RecoveryTransaction) error) error {
	return s.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		rtx, ok := tx.(lineage.RecoveryTransaction)
		if !ok {
			return lineage.ErrUnsupported
		}
		return change(rtx)
	})
}

// applyRecovery installs the proof context a state read is allowed to use. A disabled read installs
// the empty set without touching the trust tables. A resolver error fails the read closed: it never
// returns a state with authority it could not verify.
func (t *protocolTx) applyRecovery(state *lineage.State) error {
	var set lineage.RecoveryProofSet
	if t.recoveryEnabled {
		resolved, err := lineage.ResolveRecoveryProofs(t, *state, true, t.recoveryNow)
		if err != nil {
			return err
		}
		set = resolved
	}
	lineage.ApplyRecoveryProofs(state, set)
	return nil
}

func (t *protocolTx) read(out any, query string, args ...any) error {
	var raw string
	if err := t.tx.QueryRowContext(t.ctx, query, args...).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return lineage.ErrMissing
		}
		return err
	}
	return json.Unmarshal([]byte(raw), out)
}

func (t *protocolTx) write(value any, query string, args ...any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	args = append(args, string(raw))
	_, err = t.tx.ExecContext(t.ctx, query, args...)
	return err
}

func (t *protocolTx) Runtime(device string) (lineage.Runtime, error) {
	var r lineage.Runtime
	err := t.read(&r, `SELECT state_json FROM protocol_runtimes WHERE device_id=?`, device)
	return r, err
}
func (t *protocolTx) PutRuntime(r lineage.Runtime) error {
	return t.write(r, `INSERT INTO protocol_runtimes(device_id,state_json) VALUES(?,?) ON CONFLICT(device_id) DO UPDATE SET state_json=excluded.state_json`, r.DeviceID)
}
func (t *protocolTx) Copy(id string) (lineage.Copy, error) {
	var c lineage.Copy
	err := t.read(&c, `SELECT state_json FROM protocol_copies WHERE copy_id=?`, id)
	return c, err
}
func (t *protocolTx) PutCopy(c lineage.Copy) error {
	// Surface duplicate physical identities as a domain conflict, while real
	// storage errors remain distinguishable from invalid client requests.
	if c.LineageID != "" {
		var other string
		err := t.tx.QueryRowContext(t.ctx, `SELECT copy_id FROM protocol_copies WHERE device_id=? AND home_id=? AND file_instance_id=? AND native_key=? AND lineage_id<>'' AND copy_id<>?`, c.DeviceID, c.HomeID, c.FileInstanceID, c.NativeKey, c.ID).Scan(&other)
		if err == nil {
			return lineage.ErrConflict
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	return t.write(c, `INSERT INTO protocol_copies(copy_id,device_id,home_id,file_instance_id,native_key,lineage_id,state_json) VALUES(?,?,?,?,?,?,?) ON CONFLICT(copy_id) DO UPDATE SET home_id=excluded.home_id,file_instance_id=excluded.file_instance_id,lineage_id=excluded.lineage_id,state_json=excluded.state_json`, c.ID, c.DeviceID, c.HomeID, c.FileInstanceID, c.NativeKey, c.LineageID)
}
func (t *protocolTx) State(id string) (lineage.State, error) {
	var s lineage.State
	err := t.read(&s, `SELECT state_json FROM protocol_lineages WHERE lineage_id=?`, id)
	if err != nil {
		return s, err
	}
	if err := t.applyRecovery(&s); err != nil {
		return lineage.State{}, err
	}
	return s, nil
}
func (t *protocolTx) PutState(s lineage.State) error {
	// Recovery, Recoverable and RecoverableCheckpoint are derived display hints. Dropping them
	// here keeps immutable checkpoint rows untouched and prevents a persisted boolean from
	// surviving a restart, a revocation or a disabled resolver as apparent authority.
	s.Recovery = nil
	s.Recoverable = false
	s.RecoverableCheckpoint = ""
	s.Restorable = false
	s.RestorableCheckpoint = ""
	// Compare against the stored row so the entity-id mirror only changes for
	// Runs that actually appeared or disappeared. The historical adapter ran two
	// statements per Run on every state write even when nothing changed.
	previousRuns, err := t.storedRunIDs(s.ID)
	if err != nil {
		return err
	}
	if err := t.write(s, `INSERT INTO protocol_lineages(lineage_id,state_json) VALUES(?,?) ON CONFLICT(lineage_id) DO UPDATE SET state_json=excluded.state_json`, s.ID); err != nil {
		return err
	}
	return t.syncRunEntityIDs(s.ID, previousRuns, s.Runs)
}

// storedRunIDs reads the run identity set of the row a PutState replaces. A nil
// map means there was no previous row (or it could not be decoded), in which
// case every current Run is registered as before.
func (t *protocolTx) storedRunIDs(lineageID string) (map[string]struct{}, error) {
	var raw string
	err := t.tx.QueryRowContext(t.ctx, `SELECT state_json FROM protocol_lineages WHERE lineage_id=?`, lineageID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var previous lineage.State
	if err := json.Unmarshal([]byte(raw), &previous); err != nil || previous.Runs == nil {
		return nil, nil
	}
	ids := make(map[string]struct{}, len(previous.Runs))
	for id := range previous.Runs {
		ids[id] = struct{}{}
	}
	return ids, nil
}

// syncRunEntityIDs mirrors the changed Runs into protocol_entity_ids. Added Runs
// keep the global uniqueness check; removed Runs are deleted by lineage so a
// reused Run ID in another lineage is not blocked forever.
func (t *protocolTx) syncRunEntityIDs(lineageID string, previous map[string]struct{}, runs map[string]lineage.Run) error {
	for id := range runs {
		if previous != nil {
			if _, existed := previous[id]; existed {
				continue
			}
		}
		var existing string
		err := t.tx.QueryRowContext(t.ctx, `SELECT lineage_id FROM protocol_entity_ids WHERE kind='run' AND id=?`, id).Scan(&existing)
		if err == nil && existing != lineageID {
			return lineage.ErrConflict
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err = t.tx.ExecContext(t.ctx, `INSERT OR IGNORE INTO protocol_entity_ids(kind,id,lineage_id) VALUES('run',?,?)`, id, lineageID); err != nil {
			return err
		}
	}
	// Only a replaced row can have lost Runs: a brand-new row had none. Read the
	// registered ids once and delete exactly the stale ones.
	if previous == nil {
		return nil
	}
	rows, err := t.tx.QueryContext(t.ctx, `SELECT id FROM protocol_entity_ids WHERE kind='run' AND lineage_id=?`, lineageID)
	if err != nil {
		return err
	}
	var stale []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		if _, ok := runs[id]; !ok {
			stale = append(stale, id)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, id := range stale {
		if _, err := t.tx.ExecContext(t.ctx, `DELETE FROM protocol_entity_ids WHERE kind='run' AND lineage_id=? AND id=?`, lineageID, id); err != nil {
			return err
		}
	}
	return nil
}

func (t *protocolTx) DeleteState(id string) error {
	// Foreign-key children first, then the lineage itself. Copies are physical
	// registrations bound to this lineage; discovery rows stay so the native
	// session can be imported again.
	for _, query := range []string{
		`DELETE FROM protocol_history WHERE lineage_id=?`,
		`DELETE FROM protocol_live_items WHERE lineage_id=?`,
		`DELETE FROM protocol_live_batches WHERE lineage_id=?`,
		`DELETE FROM protocol_live_heads WHERE lineage_id=?`,
		`DELETE FROM protocol_live_status WHERE lineage_id=?`,
		`DELETE FROM protocol_object_pins WHERE lineage_id=?`,
		`DELETE FROM protocol_live_pins WHERE lineage_id=?`,
		// Recovery evidence goes child first: pins, then acceptances, then tasks. The
		// revocation audit has no foreign key and stays, so a deleted lineage remains auditable.
		`DELETE FROM protocol_recovery_pins WHERE lineage_id=?`,
		`DELETE FROM protocol_recovery_acceptances WHERE lineage_id=?`,
		`DELETE FROM protocol_recovery_challenges WHERE lineage_id=?`,
		`DELETE FROM protocol_entity_ids WHERE lineage_id=?`,
		`DELETE FROM execution_operation_journal WHERE lineage_id=?`,
		// Approval prompts and idempotency receipts have no foreign key to the
		// lineage. Without this cascade a deleted session left its prompt rows and
		// its receipt JSON (which embeds the deleted state) in the database.
		`DELETE FROM execution_approvals WHERE session_key=?`,
		`DELETE FROM protocol_copies WHERE lineage_id=?`,
		`UPDATE protocol_listening SET lineage_id='',copy_id='',selected=0 WHERE lineage_id=?`,
		`DELETE FROM protocol_lineages WHERE lineage_id=?`,
	} {
		if _, err := t.tx.ExecContext(t.ctx, query, id); err != nil {
			return err
		}
	}
	// Batch-keyed receipts use "<lineage>:<leaseId>" as principal. The remaining
	// receipts name the lineage inside their serialized result/summary.
	prefix := id + ":"
	if _, err := t.tx.ExecContext(t.ctx, `DELETE FROM protocol_receipts WHERE operation='history.batch' AND substr(principal,1,?)=?`, len(prefix), prefix); err != nil {
		return err
	}
	_, err := t.tx.ExecContext(t.ctx, `DELETE FROM protocol_receipts WHERE json_extract(receipt_json,'$.result.state.lineageId')=? OR json_extract(receipt_json,'$.summary.stateId')=?`, id, id)
	return err
}

func (t *protocolTx) States() ([]lineage.State, error) {
	rows, err := t.tx.QueryContext(t.ctx, `SELECT state_json FROM protocol_lineages ORDER BY lineage_id`)
	if err != nil {
		return nil, err
	}
	// Read every row and close the cursor before the per-state proof queries run. One writer
	// connection cannot resolve a proof while a cursor from the same transaction is open.
	var raws []string
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return nil, err
		}
		raws = append(raws, raw)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	out := make([]lineage.State, 0, len(raws))
	for _, raw := range raws {
		var s lineage.State
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			return nil, err
		}
		if err := t.applyRecovery(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}
func (t *protocolTx) Copies() ([]lineage.Copy, error) {
	rows, err := t.tx.QueryContext(t.ctx, `SELECT state_json FROM protocol_copies ORDER BY copy_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []lineage.Copy{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var c lineage.Copy
		if err := json.Unmarshal([]byte(raw), &c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
func (t *protocolTx) Receipt(principal, kind, id string) (lineage.Receipt, error) {
	var r lineage.Receipt
	err := t.read(&r, `SELECT receipt_json FROM protocol_receipts WHERE principal=? AND operation=? AND request_id=?`, principal, kind, id)
	return r, err
}
func (t *protocolTx) PutReceipt(principal, kind, id string, r lineage.Receipt) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO protocol_receipts(principal,operation,request_id,receipt_json,created_at) VALUES(?,?,?,?,?)`, principal, kind, id, string(raw), now()); err != nil {
		return err
	}
	// A lease renewal is replay-safe, so its receipts are bounded rather than
	// accumulating for the lifetime of a Runner.
	if !ephemeralReceipt(kind) {
		return nil
	}
	return t.pruneEphemeralReceipts(principal, kind)
}
func (t *protocolTx) HeadAt(id string, records int64) (lineage.Head, error) {
	if records == 0 {
		return lineage.EmptyHead(), nil
	}
	h := lineage.Head{Records: records}
	err := t.tx.QueryRowContext(t.ctx, `SELECT history_offset,chain_hash FROM protocol_history WHERE lineage_id=? AND record_count=?`, id, records).Scan(&h.Offset, &h.Hash)
	if errors.Is(err, sql.ErrNoRows) {
		return h, lineage.ErrMissing
	}
	return h, err
}
func (t *protocolTx) Append(id string, base lineage.Head, lines []string) (*sessions.HubEvent, error) {
	h := base
	for _, line := range lines {
		var err error
		h, err = lineage.Advance(h, []string{line})
		if err != nil {
			return nil, err
		}
		if _, err = t.tx.ExecContext(t.ctx, `INSERT INTO protocol_history(lineage_id,record_count,history_offset,chain_hash,line) VALUES(?,?,?,?,?)`, id, h.Records, h.Offset, h.Hash, line); err != nil {
			return nil, err
		}
	}
	state, err := t.RecoveryState(id)
	if err != nil {
		return nil, err
	}
	if state.Lease == nil {
		return nil, lineage.ErrFenced
	}
	copy, err := t.Copy(state.Lease.CopyID)
	if err != nil {
		return nil, err
	}
	event := sessions.HubEvent{EventType: "history_appended", DeviceID: copy.DeviceID, SessionKey: copy.NativeKey, RepoKey: state.RepoKey, CommittedOffset: h.Offset, SyncedRecords: h.Records, CreatedAt: now()}
	res, err := t.tx.ExecContext(t.ctx, `INSERT INTO hub_events(event_type,device_id,session_key,repo_key,committed_offset,synced_records,created_at) VALUES(?,?,?,?,?,?,?)`, event.EventType, event.DeviceID, event.SessionKey, event.RepoKey, event.CommittedOffset, event.SyncedRecords, event.CreatedAt)
	if err != nil {
		return nil, err
	}
	event.Seq, err = res.LastInsertId()
	return &event, err
}

func (t *protocolTx) History(id string, after int64, limit int) ([]string, error) {
	rows, err := t.tx.QueryContext(t.ctx, `SELECT line FROM protocol_history WHERE lineage_id=? AND record_count>? ORDER BY record_count LIMIT ?`, id, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	lines := []string{}
	size := 0
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return nil, err
		}
		encoded, err := json.Marshal(line)
		if err != nil {
			return nil, err
		}
		if size+len(encoded) > 4<<20 {
			break
		}
		lines = append(lines, line)
		size += len(encoded)
	}
	return lines, rows.Err()
}
func (t *protocolTx) ForkHistory(parent, child string, head lineage.Head) error {
	actual, err := t.HeadAt(parent, head.Records)
	if err != nil {
		return err
	}
	if actual != head {
		return lineage.ErrConflict
	}
	_, err = t.tx.ExecContext(t.ctx, `INSERT INTO protocol_history(lineage_id,record_count,history_offset,chain_hash,line) SELECT ?,record_count,history_offset,chain_hash,line FROM protocol_history WHERE lineage_id=? AND record_count<=?`, child, parent, head.Records)
	return err
}
func (t *protocolTx) UnpinWorkspace(st lineage.State, cp lineage.Checkpoint) error {
	if _, err := t.tx.ExecContext(t.ctx, "DELETE FROM blob_refs WHERE kind=? AND repo_key=? AND owner_device_id=?", lineage.WorkspaceBlobKind(cp.ID), st.RepoKey, cp.Claim.Runtime.DeviceID); err != nil {
		return err
	}
	_, err := t.tx.ExecContext(t.ctx, "DELETE FROM protocol_object_pins WHERE lineage_id=? AND checkpoint_id=?", st.ID, cp.ID)
	return err
}
func (t *protocolTx) Pin(state lineage.State, copy lineage.Copy, cp lineage.Checkpoint) error {
	objects := append([]string{cp.Manifest}, cp.Objects...)
	// A code binding names two more CAS objects. They are pinned in this transaction,
	// so the code evidence cannot be collected while the checkpoint exists.
	if cp.Code != nil {
		objects = append(objects, cp.Code.ManifestSHA256, cp.Code.BundleSHA256)
	}
	// Hub-stored workspace supplements are pinned like any other closure object,
	// so reclamation cannot drop an asset the checkpoint still declares.
	if cp.Workspace != nil {
		for _, item := range cp.Workspace.Supplements {
			objects = append(objects, item.SHA256)
		}
	}
	if len(objects) > 4096 {
		return lineage.ErrConflict
	}
	for _, digest := range objects {
		if !lineage.ValidHash(digest) {
			return lineage.ErrConflict
		}
		var exists int
		err := t.tx.QueryRowContext(t.ctx, `SELECT 1 FROM blob_objects o JOIN blob_refs r ON r.sha256=o.sha256 WHERE o.sha256=? AND r.repo_key=? AND r.owner_device_id=? AND r.session_key=? LIMIT 1`, digest, state.RepoKey, copy.DeviceID, "device:"+copy.DeviceID+":"+copy.NativeKey).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: checkpoint object missing or outside scope", lineage.ErrConflict)
		}
		if err != nil {
			return err
		}
		if _, err = t.tx.ExecContext(t.ctx, `INSERT OR IGNORE INTO protocol_object_pins(lineage_id,checkpoint_id,sha256) VALUES(?,?,?)`, state.ID, cp.ID, digest); err != nil {
			return err
		}
	}
	return nil
}
