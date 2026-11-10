package sqlite

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"agentrepo/internal/sessions/lineage"
)

func (t *protocolTx) LiveHead(lineageID, copyID, kind string) (lineage.LiveHead, error) {
	var h lineage.LiveHead
	err := t.read(&h, `SELECT state_json FROM protocol_live_heads WHERE lineage_id=? AND copy_id=? AND kind=?`, lineageID, copyID, kind)
	return h, err
}

func (t *protocolTx) PutLiveHead(h lineage.LiveHead) error {
	return t.write(h, `INSERT INTO protocol_live_heads(lineage_id,copy_id,kind,state_json) VALUES(?,?,?,?) ON CONFLICT(lineage_id,copy_id,kind) DO UPDATE SET state_json=excluded.state_json`, h.LineageID, h.CopyID, h.Kind)
}

func (t *protocolTx) LiveBatch(lineageID, kind, batch string) (lineage.Receipt, error) {
	var r lineage.Receipt
	err := t.read(&r, `SELECT receipt_json FROM protocol_live_batches WHERE lineage_id=? AND kind=? AND batch_id=?`, lineageID, kind, batch)
	return r, err
}

func (t *protocolTx) PutLiveBatch(lineageID, kind, batch string, r lineage.Receipt) error {
	return t.write(r, `INSERT INTO protocol_live_batches(lineage_id,kind,batch_id,receipt_json) VALUES(?,?,?,?)`, lineageID, kind, batch)
}

// AppendLive stores items as JSON. Projection text is copied into search_text,
// the only field that text search reads.
func (t *protocolTx) AppendLive(lineageID string, items []lineage.LiveItem) error {
	for _, item := range items {
		text := ""
		if item.Projection != nil {
			parts := make([]string, 0, len(item.Projection.Messages))
			for _, m := range item.Projection.Messages {
				parts = append(parts, m.Text)
			}
			text = strings.Join(parts, "\n")
		}
		item.Seq = 0
		raw, err := json.Marshal(item)
		if err != nil {
			return err
		}
		if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO protocol_live_items(lineage_id,kind,copy_id,batch_id,search_text,item_json) VALUES(?,?,?,?,?,?)`,
			lineageID, item.Kind, item.CopyID, item.BatchID, text, string(raw)); err != nil {
			return err
		}
	}
	return nil
}

func (t *protocolTx) LiveItems(lineageID, kind string, after int64, limit int) ([]lineage.LiveItem, error) {
	rows, err := t.tx.QueryContext(t.ctx, `SELECT seq,item_json FROM protocol_live_items WHERE lineage_id=? AND kind=? AND seq>? ORDER BY seq LIMIT ?`, lineageID, kind, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanLiveItems(rows)
}

// LiveItemsBefore reads one conversation window backwards from before. The
// newest-first order keeps the query on the same index as the forward pager, so
// opening a long session never scans its whole projection history.
func (t *protocolTx) LiveItemsBefore(lineageID, kind string, before int64, limit int) ([]lineage.LiveItem, error) {
	if before > 0 {
		rows, err := t.tx.QueryContext(t.ctx, `SELECT seq,item_json FROM protocol_live_items WHERE lineage_id=? AND kind=? AND seq<? ORDER BY seq DESC LIMIT ?`, lineageID, kind, before, limit)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		return scanLiveItems(rows)
	}
	rows, err := t.tx.QueryContext(t.ctx, `SELECT seq,item_json FROM protocol_live_items WHERE lineage_id=? AND kind=? ORDER BY seq DESC LIMIT ?`, lineageID, kind, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanLiveItems(rows)
}

func (t *protocolTx) SearchLive(lineageID, query string, limit int) ([]lineage.LiveItem, error) {
	// instr with lower() is a plain substring match, so user input cannot act as
	// a LIKE pattern. lower() folds ASCII only, which is what the match needs.
	rows, err := t.tx.QueryContext(t.ctx, `SELECT seq,item_json FROM protocol_live_items WHERE lineage_id=? AND kind='projection' AND instr(lower(search_text),lower(?))>0 ORDER BY seq DESC LIMIT ?`, lineageID, query, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanLiveItems(rows)
}

func scanLiveItems(rows *sql.Rows) ([]lineage.LiveItem, error) {
	out := []lineage.LiveItem{}
	for rows.Next() {
		var seq int64
		var raw string
		if err := rows.Scan(&seq, &raw); err != nil {
			return nil, err
		}
		var item lineage.LiveItem
		if err := json.Unmarshal([]byte(raw), &item); err != nil {
			return nil, err
		}
		item.Seq = seq
		out = append(out, item)
	}
	return out, rows.Err()
}

// ObjectOwned uses the same identity rule as Pin: the reference must carry this
// lineage's repository and this copy's device session key. Object rows alone are
// not ownership, because another device could have uploaded the same bytes.
func (t *protocolTx) ObjectOwned(state lineage.State, copy lineage.Copy, sha string, size int64, kind string) (bool, error) {
	var one int
	err := t.tx.QueryRowContext(t.ctx, `SELECT 1 FROM blob_objects o JOIN blob_refs r ON r.sha256=o.sha256
		WHERE o.sha256=? AND (?<0 OR o.size=?) AND r.repo_key=? AND r.owner_device_id=? AND r.session_key=? AND (?='' OR r.kind=?) LIMIT 1`,
		sha, size, size, state.RepoKey, copy.DeviceID, "device:"+copy.DeviceID+":"+copy.NativeKey, kind, kind).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// PinLive records the objects of an accepted live batch. The rows are removed with
// the lineage. A referenced object cannot be deleted while they exist.
func (t *protocolTx) PinLive(state lineage.State, kind, batch string, shas []string) error {
	for _, sha := range shas {
		if !lineage.ValidHash(sha) {
			return lineage.ErrConflict
		}
		if _, err := t.tx.ExecContext(t.ctx, `INSERT OR IGNORE INTO protocol_live_pins(lineage_id,kind,batch_id,sha256) VALUES(?,?,?,?)`, state.ID, kind, batch, sha); err != nil {
			return err
		}
	}
	return nil
}
