package agentstate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/sessions"
)

type stubIDStateAdapter struct {
	Adapter
	name  string
	allow func(string) bool
}

func (a stubIDStateAdapter) Name() string { return a.name }
func (a stubIDStateAdapter) VersionRange() (Version, Version) {
	return Version{1, 0, 0}, Version{9, 0, 0}
}
func (a stubIDStateAdapter) MainKind() string                   { return KindTranscript }
func (a stubIDStateAdapter) FileKinds() map[string]bool         { return map[string]bool{KindTranscript: true} }
func (a stubIDStateAdapter) ValidateManifest(Manifest) error    { return nil }
func (a stubIDStateAdapter) ValidateData(json.RawMessage) error { return nil }
func (a stubIDStateAdapter) ValidateFile(Manifest, File) error  { return nil }

type stubValidatedIDStateAdapter struct {
	stubIDStateAdapter
}

func (a stubValidatedIDStateAdapter) ValidSessionID(id string) bool { return a.allow(id) }

func TestValidateManifestSessionID(t *testing.T) {
	sum := sha256.Sum256([]byte("test"))
	hexSum := hex.EncodeToString(sum[:])

	makeManifest := func(agent, id string) Manifest {
		return Manifest{
			Format:           ManifestFormat,
			Agent:            agent,
			CLIVersion:       "1.2.3",
			NativeSessionID:  id,
			SessionKey:       sessions.Key(agent, id),
			SourceOS:         "linux",
			SourceCWD:        "/repo",
			SourceProjectDir: "proj",
			Files: []File{{
				Path:   "sessions/main.jsonl",
				Kind:   KindTranscript,
				SHA256: hexSum,
			}},
			CreatedAt: time.Unix(1700000000, 0).UTC(),
		}
	}

	sesAdapter := stubValidatedIDStateAdapter{
		stubIDStateAdapter: stubIDStateAdapter{
			name:  "custom",
			allow: func(id string) bool { return strings.HasPrefix(id, "ses_") },
		},
	}
	permissiveAdapter := stubValidatedIDStateAdapter{
		stubIDStateAdapter: stubIDStateAdapter{
			name:  "permissive",
			allow: func(string) bool { return true },
		},
	}
	defaultUUIDAdapter := stubIDStateAdapter{name: "uuidonly"}

	engine := New(sesAdapter, permissiveAdapter, defaultUUIDAdapter)

	if err := engine.ValidateManifest(makeManifest("custom", "ses_manifest_1")); err != nil {
		t.Fatalf("expected custom ses_ ID manifest to validate, got %v", err)
	}

	for _, bad := range []string{"../ses_1", `ses\1`, "ses/1", "ses\x001", strings.Repeat("a", 129)} {
		err := engine.ValidateManifest(makeManifest("permissive", bad))
		if err == nil || !strings.Contains(err.Error(), "原生会话 ID 格式无效") {
			t.Fatalf("expected invalid session ID error for %q, got %v", bad, err)
		}
	}

	if err := engine.ValidateManifest(makeManifest("uuidonly", "ses_manifest_1")); err == nil || !strings.Contains(err.Error(), "原生会话 ID 格式无效") {
		t.Fatalf("expected default adapter without validator to reject non-UUID, got %v", err)
	} else if strings.Contains(err.Error(), "UUID") {
		t.Fatalf("ValidateManifest error should not hardcode UUID wording: %v", err)
	}
}
