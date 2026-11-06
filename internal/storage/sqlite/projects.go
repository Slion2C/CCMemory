package sqlite

import (
	"agentrepo/internal/sessions/lineage"
	"errors"
)

func (t *protocolTx) WorkspaceCatalog() (lineage.WorkspaceCatalog, error) {
	var out lineage.WorkspaceCatalog
	err := t.read(&out, `SELECT state_json FROM project_workspace_catalog WHERE id=1`)
	if errors.Is(err, lineage.ErrMissing) {
		err = nil
	}
	return out, err
}
func (t *protocolTx) PutWorkspaceCatalog(c lineage.WorkspaceCatalog) error {
	return t.write(c, `INSERT INTO project_workspace_catalog(id,state_json) VALUES(1,?) ON CONFLICT(id) DO UPDATE SET state_json=excluded.state_json`)
}
