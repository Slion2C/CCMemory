package sqlite

import "agentrepo/internal/sessions/lineage"

func (t *protocolTx) Listening(device string) ([]lineage.Listening, error) {
	rows, err := t.tx.QueryContext(t.ctx, `SELECT id,copy_id,device_id,lineage_id,native_key,repo_key,title,agent,cwd,selected,present,updated_at FROM protocol_listening WHERE (?='' OR device_id=?) ORDER BY device_id,id`, device, device)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []lineage.Listening{}
	for rows.Next() {
		var v lineage.Listening
		var selected, present int
		var updated string
		if err = rows.Scan(&v.ID, &v.CopyID, &v.DeviceID, &v.LineageID, &v.NativeKey, &v.RepoKey, &v.Title, &v.Agent, &v.CWD, &selected, &present, &updated); err != nil {
			return nil, err
		}
		v.Selected, v.Present = selected != 0, present != 0
		if v.UpdatedAt, err = parseStamp(updated); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (t *protocolTx) PutListening(v lineage.Listening) error {
	selected, present := 0, 0
	if v.Selected {
		selected = 1
	}
	if v.Present {
		present = 1
	}
	_, err := t.tx.ExecContext(t.ctx, `INSERT INTO protocol_listening(device_id,id,copy_id,lineage_id,native_key,repo_key,title,agent,cwd,selected,present,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(device_id,id) DO UPDATE SET copy_id=excluded.copy_id,lineage_id=excluded.lineage_id,native_key=excluded.native_key,repo_key=excluded.repo_key,title=excluded.title,agent=excluded.agent,cwd=excluded.cwd,selected=excluded.selected,present=excluded.present,updated_at=excluded.updated_at`,
		v.DeviceID, v.ID, v.CopyID, v.LineageID, v.NativeKey, v.RepoKey, v.Title, v.Agent, v.CWD, selected, present, stamp(v.UpdatedAt))
	return err
}
