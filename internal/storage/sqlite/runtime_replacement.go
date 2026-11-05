package sqlite

import (
	"agentrepo/internal/sessions/lineage"
	"encoding/json"
	"time"
)

func (t *protocolTx) Replacement(id string) (lineage.RuntimeReplacement, error) {
	var value lineage.RuntimeReplacement
	err := t.read(&value, `SELECT state_json FROM protocol_runtime_replacements WHERE id=?`, id)
	return value, err
}

func (t *protocolTx) Replacements(device string, after time.Time) ([]lineage.RuntimeReplacement, error) {
	query := `SELECT state_json FROM protocol_runtime_replacements WHERE expires_at>? ORDER BY expires_at DESC,id LIMIT 64`
	args := []any{stamp(after)}
	if device != "" {
		query = `SELECT state_json FROM protocol_runtime_replacements WHERE device_id=? AND expires_at>? ORDER BY expires_at DESC,id LIMIT 64`
		args = []any{device, stamp(after)}
	}
	rows, err := t.tx.QueryContext(t.ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []lineage.RuntimeReplacement{}
	for rows.Next() {
		var raw string
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		var value lineage.RuntimeReplacement
		if err = json.Unmarshal([]byte(raw), &value); err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	return out, rows.Err()
}

func (t *protocolTx) PutReplacement(value lineage.RuntimeReplacement) error {
	used := ""
	if value.UsedAt != nil {
		used = stamp(*value.UsedAt)
	}
	return t.write(value, `INSERT INTO protocol_runtime_replacements(id,device_id,expires_at,used_at,state_json) VALUES(?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET used_at=excluded.used_at,state_json=excluded.state_json`, value.ID, value.OldRuntime.DeviceID, stamp(value.ExpiresAt), used)
}
