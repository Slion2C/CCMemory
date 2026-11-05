package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

func (s *Store) displayLineage(ctx context.Context, device, native, repo string) (lineage.State, bool, error) {
	var raw string
	err := s.read.QueryRowContext(ctx, `SELECT l.state_json FROM protocol_copies c JOIN protocol_lineages l ON l.lineage_id=c.lineage_id WHERE c.device_id=? AND c.native_key=? AND json_extract(l.state_json,'$.repoKey')=? AND json_extract(l.state_json,'$.historyHead.recordCount')>0 ORDER BY c.rowid DESC LIMIT 1`, device, native, repo).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return lineage.State{}, false, nil
	}
	if err != nil {
		return lineage.State{}, false, err
	}
	var state lineage.State
	err = json.Unmarshal([]byte(raw), &state)
	if err == nil {
		lineage.NormalizeLegacyState(&state)
	}
	return state, true, err
}

// Messages are a projection of canonical records, not a second writable history.
func (s *Store) readProtocolHistory(ctx context.Context, state lineage.State, before int64) (sessions.History, error) {
	h := sessions.History{Messages: []sessions.Message{}, Warnings: []string{}, WarningDetails: []sessions.WarningDetail{}}
	query := `SELECT record_count*1000000+CAST(j.key AS INTEGER)+1 AS seq,j.value FROM protocol_history,json_each(line,'$.messages') j WHERE lineage_id=?`
	args := []any{state.ID}
	if before > 0 {
		query += ` AND record_count*1000000+CAST(j.key AS INTEGER)+1 < ?`
		args = append(args, before)
	}
	query += ` ORDER BY seq DESC LIMIT ?`
	args = append(args, historyPageSize+1)
	rows, err := s.read.QueryContext(ctx, query, args...)
	if err != nil {
		return h, err
	}
	defer rows.Close()
	type value struct {
		seq     int64
		message sessions.Message
	}
	var values []value
	for rows.Next() {
		var v value
		var raw string
		if err = rows.Scan(&v.seq, &raw); err != nil {
			return h, err
		}
		if err = json.Unmarshal([]byte(raw), &v.message); err != nil {
			return h, err
		}
		values = append(values, v)
	}
	if err = rows.Err(); err != nil {
		return h, err
	}
	h.HasMore = len(values) > historyPageSize
	if h.HasMore {
		values = values[:historyPageSize]
	}
	for i := len(values) - 1; i >= 0; i-- {
		h.Messages = append(h.Messages, values[i].message)
	}
	if len(values) > 0 {
		h.Before = values[len(values)-1].seq
	}
	return h, nil
}
