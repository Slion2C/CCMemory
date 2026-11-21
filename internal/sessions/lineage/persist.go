package lineage

import "encoding/json"

// persistedStateKey is the exact JSON a state row stores. The derived recovery
// hints are dropped, matching the storage adapter, so two states with one key
// produce the same row.
func persistedStateKey(st State) (string, error) {
	st.Recovery = nil
	st.Recoverable = false
	st.RecoverableCheckpoint = ""
	st.Restorable = false
	st.RestorableCheckpoint = ""
	raw, err := json.Marshal(st)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// putStateIfChanged persists a read path's state only when the transition
// changed what would be stored. Polling a snapshot must not rewrite every
// lineage row (and the WAL) on each tick while nothing expired.
func putStateIfChanged(tx StateTx, state *State, before string) error {
	after, err := persistedStateKey(*state)
	if err != nil {
		return err
	}
	if after == before {
		return nil
	}
	return tx.PutState(*state)
}

// StateStorageKey is the exact JSON a state row stores, without the derived
// recovery hints. The SQLite adapter uses it to tell whether applying the
// clock/runtime fences actually changed a read projection, so a pure read does
// not rewrite a row it did not change.
func StateStorageKey(st State) (string, error) {
	return persistedStateKey(st)
}

// persistedCatalogKey is the exact JSON the workspace catalog row stores.
func persistedCatalogKey(c WorkspaceCatalog) (string, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}
