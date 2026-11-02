package sessionfs

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"agentrepo/internal/sessions"
)

// LegacyAnnotations reads metadata.json without ever replacing or modifying it.
type LegacyAnnotations struct{ File string }

func (l LegacyAnnotations) Path() string { return l.File }
func (l LegacyAnnotations) Read() (map[string]sessions.Annotation, string, error) {
	raw, err := os.ReadFile(l.File)
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", err
	}
	if err != nil {
		return nil, "", fmt.Errorf("无法读取管理属性文件 %s：%v", l.File, err)
	}
	var data map[string]sessions.Annotation
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, "", fmt.Errorf("%w：%s（%v）", sessions.ErrMetadataCorrupt, l.File, err)
	}
	sum := sha256.Sum256(raw)
	return data, hex.EncodeToString(sum[:]), nil
}

var _ sessions.LegacyAnnotations = LegacyAnnotations{}
