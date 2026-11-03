package sessions

import "encoding/json"

// UnmarshalJSON accepts the pre-file-head wire form (a bare offset) so a
// runner can reconnect to an older Hub while newer Hubs send the full cursor.
func (c *HistoryCursor) UnmarshalJSON(data []byte) error {
	var offset int64
	if err := json.Unmarshal(data, &offset); err == nil {
		*c = HistoryCursor{Offset: offset}
		return nil
	}
	type cursor HistoryCursor
	var decoded cursor
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*c = HistoryCursor(decoded)
	return nil
}
