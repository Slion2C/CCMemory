package records

import (
	"encoding/json"
	"os"

	"agentrepo/internal/platform/atomicfile"
)

// Read decodes one launch, state or endpoint record. It preserves the original
// filesystem or JSON error so the caller can report a missing or corrupt record.
func Read[T any](path string) (T, error) {
	var value T
	data, err := os.ReadFile(path)
	if err != nil {
		return value, err
	}
	err = json.Unmarshal(data, &value)
	return value, err
}

// Write publishes a complete record using the same atomic replacement policy
// for Manager acknowledgements and Worker status/endpoint updates.
func Write(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return atomicfile.Write(path, data)
}
