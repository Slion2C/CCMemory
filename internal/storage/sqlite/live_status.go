package sqlite

import (
	"agentrepo/internal/sessions/lineage"
	"database/sql"
	"encoding/json"
	"errors"
)

func (t *protocolTx) LiveStatus(id string) (lineage.LiveStatusRecord, error) {
	var record lineage.LiveStatusRecord
	var raw string
	err := t.tx.QueryRowContext(t.ctx, `SELECT state_json,digest FROM protocol_live_status WHERE lineage_id=?`, id).Scan(&raw, &record.Digest)
	if errors.Is(err, sql.ErrNoRows) {
		return record, lineage.ErrMissing
	}
	if err != nil {
		return record, err
	}
	err = json.Unmarshal([]byte(raw), &record)
	return record, err
}
func (t *protocolTx) PutLiveStatus(record lineage.LiveStatusRecord) error {
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	_, err = t.tx.ExecContext(t.ctx, `INSERT INTO protocol_live_status(lineage_id,state_json,digest) VALUES(?,?,?) ON CONFLICT(lineage_id) DO UPDATE SET state_json=excluded.state_json,digest=excluded.digest`, record.LineageID, string(raw), record.Digest)
	return err
}
