package livesync

import (
	"encoding/json"
	"errors"
	"os"

	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/sessions/lineage"
)

// HasPending makes durable outboxes ready immediately after restart; replay
// must not wait for the debounce of a newly observed source signature.
func (s ProjectionStore) HasPending(source string) (bool, error) {
	_, err := os.Stat(s.stem(source) + ".pending.json")
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

type projectionObjectAck struct {
	Version   int    `json:"version"`
	SourceKey string `json:"sourceKey"`
	BatchID   string `json:"batchId"`
	SHA256    string `json:"sha256"`
}

func (s ProjectionStore) objectAcked(source, batch, digest string) (bool, error) {
	raw, err := os.ReadFile(s.stem(source) + ".upload-ack.json")
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var ack projectionObjectAck
	if err := json.Unmarshal(raw, &ack); err != nil {
		return false, err
	}
	if ack.Version != 1 || ack.SourceKey != source || ack.BatchID == "" || !lineage.ValidHash(ack.SHA256) {
		return false, errors.New("projection upload ACK corrupt")
	}
	if ack.BatchID == batch && ack.SHA256 != digest {
		return false, ErrPublishMismatch
	}
	return ack.BatchID == batch && ack.SHA256 == digest, nil
}

func (s ProjectionStore) saveObjectAck(source, batch, digest string) error {
	raw, err := json.Marshal(projectionObjectAck{Version: 1, SourceKey: source, BatchID: batch, SHA256: digest})
	if err != nil {
		return err
	}
	return atomicfile.Write(s.stem(source)+".upload-ack.json", raw)
}
