package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

var _ lineage.Store = (*Store)(nil)

type protocolTx struct {
	ctx context.Context
	tx  *sql.Tx
}

func (s *Store) ProtocolTransaction(ctx context.Context, change func(lineage.Transaction) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Finish admitted local transactions; cancellation of modernc SELECT can
	// leak Windows file handles. HTTP shutdown joins admitted handlers.
	ctx = context.WithoutCancel(ctx)
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := change(&protocolTx{ctx: ctx, tx: tx}); err != nil {
		return err
	}
	return tx.Commit()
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
	if err == nil {
		lineage.NormalizeLegacyState(&s)
	}
	return s, err
}
func (t *protocolTx) PutState(s lineage.State) error {
	if err := t.write(s, `INSERT INTO protocol_lineages(lineage_id,state_json) VALUES(?,?) ON CONFLICT(lineage_id) DO UPDATE SET state_json=excluded.state_json`, s.ID); err != nil {
		return err
	}
	for id := range s.Runs {
		var existing string
		err := t.tx.QueryRowContext(t.ctx, `SELECT lineage_id FROM protocol_entity_ids WHERE kind='run' AND id=?`, id).Scan(&existing)
		if err == nil && existing != s.ID {
			return lineage.ErrConflict
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err = t.tx.ExecContext(t.ctx, `INSERT OR IGNORE INTO protocol_entity_ids(kind,id,lineage_id) VALUES('run',?,?)`, id, s.ID); err != nil {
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
		`DELETE FROM protocol_entity_ids WHERE lineage_id=?`,
		`DELETE FROM execution_operation_journal WHERE lineage_id=?`,
		`DELETE FROM protocol_copies WHERE lineage_id=?`,
		`UPDATE protocol_listening SET lineage_id='',copy_id='',selected=0 WHERE lineage_id=?`,
		`DELETE FROM protocol_lineages WHERE lineage_id=?`,
	} {
		if _, err := t.tx.ExecContext(t.ctx, query, id); err != nil {
			return err
		}
	}
	return nil
}

func (t *protocolTx) States() ([]lineage.State, error) {
	rows, err := t.tx.QueryContext(t.ctx, `SELECT state_json FROM protocol_lineages ORDER BY lineage_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []lineage.State{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var s lineage.State
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			return nil, err
		}
		lineage.NormalizeLegacyState(&s)
		out = append(out, s)
	}
	return out, rows.Err()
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
	return t.write(r, `INSERT INTO protocol_receipts(principal,operation,request_id,receipt_json) VALUES(?,?,?,?)`, principal, kind, id)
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
	state, err := t.State(id)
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
