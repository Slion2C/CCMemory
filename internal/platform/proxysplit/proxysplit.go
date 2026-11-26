// Package proxysplit configures a Windows proxy client so that the Tailscale
// MagicDNS origin stays reachable while the client keeps system-proxy mode on.
//
// The scope is deliberately narrow. It only reads and edits the client's own
// bypass list, because that is the single setting that decides whether the
// browser consults the proxy for *.ts.net. Subscriptions, generated runtime
// configs, databases and DNS/TUN settings are never touched.
package proxysplit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Client identifies one supported proxy client.
type Client string

const (
	ClientFlClash    Client = "flclash"
	ClientClashVerge Client = "clash-verge-rev"
)

// DomainSuffix is the only entry this feature adds. The older advice also
// covered the whole 100.* range, which is wider than Tailscale's
// 100.64.0.0/10; a first release must not invent that wildcard for a user.
const DomainSuffix = "*.ts.net"

// ProxyMode is what the client itself reports about how it intercepts traffic.
type ProxyMode string

const (
	ModeSystemProxy ProxyMode = "system-proxy"
	ModeTUN         ProxyMode = "tun"
	ModePAC         ProxyMode = "pac"
	ModeUnknown     ProxyMode = "unknown"
)

// Status is the coarse state of one detected client.
type Status string

const (
	// StatusReady means the client can be configured automatically.
	StatusReady Status = "ready"
	// StatusManual means the client is detected but needs a human step first.
	StatusManual Status = "manual"
	// StatusUnsupported means this build will not write that client's config.
	StatusUnsupported Status = "unsupported"
)

// Detection is one client as seen on this machine.
type Detection struct {
	Client Client
	Name   string
	// Version is empty when it could not be read without guessing.
	Version string
	// ConfigPath is the file the feature would edit.
	ConfigPath string
	Running    bool
	Mode       ProxyMode
	Status     Status
	// Reason explains a non-ready status in the user's language.
	Reason string
	// ManualSteps are the concrete in-client actions for a non-ready status.
	ManualSteps []string
	// Present lists wanted entries already configured; Pending lists missing ones.
	Present []string
	Pending []string
	// Revision fingerprints the current file so apply can detect a stale view.
	Revision string
	// RollbackOperationID is the newest operation that can still be undone.
	RollbackOperationID string
}

// Snapshot is the complete GET payload.
type Snapshot struct {
	Clients []Detection
	// SystemProxy describes the effective Windows proxy, not a client's claim.
	SystemProxy SystemProxyState
}

// SystemProxyState is the current user's WinINet proxy configuration.
type SystemProxyState struct {
	Enabled bool
	Server  string
	// Bypass is the effective ProxyOverride value split into entries.
	Bypass []string
	// BypassPresent records whether ProxyOverride existed at all, so a rollback
	// can tell "empty value" from "value that did not exist".
	BypassPresent bool
	// AutoConfig is the PAC script URL; a non-empty value means the bypass list
	// is not what decides routing.
	AutoConfig string
	// OwningClient is the client whose proxy server matches the registry.
	OwningClient string
	// Conflict is non-empty when more than one client claims the proxy.
	Conflict string
}

// Outcome is the result of apply or rollback.
type Outcome struct {
	// State is one of applied, already, saved-unverified, manual, restored, conflict, failed.
	State       string
	OperationID string
	// Message is a short human summary; it never contains configuration content.
	Message string
	Hints   []string
}

// Outcome states. `saved-unverified` exists because writing a config and
// confirming the browser path are two different facts.
const (
	OutcomeApplied         = "applied"
	OutcomeAlready         = "already"
	OutcomeSavedUnverified = "saved-unverified"
	OutcomeManual          = "manual"
	OutcomeRestored        = "restored"
	OutcomeConflict        = "conflict"
	OutcomeFailed          = "failed"
)

var (
	// ErrUnsupportedClient is returned for a client this build will not write.
	ErrUnsupportedClient = errors.New("该客户端不在此版本的自动配置范围内")
	// ErrStaleRevision means the file changed after it was inspected.
	ErrStaleRevision = errors.New("配置在检测后已被修改，请重新检测")
)

// Document is a parsed JSON object that re-encodes without disturbing unknown
// fields or number literals. json.Number keeps values such as 1.25 or a 64-bit
// id byte-identical instead of turning them into float64.
type Document struct {
	fields map[string]any
}

// ParseDocument decodes one JSON object.
func ParseDocument(raw []byte) (*Document, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("配置根节点不是 JSON 对象")
	}
	if decoder.More() {
		return nil, errors.New("配置包含多余内容")
	}
	return &Document{fields: object}, nil
}

// Bytes encodes the document compactly.
func (d *Document) Bytes() ([]byte, error) {
	encoded, err := json.Marshal(d.fields)
	if err != nil {
		return nil, err
	}
	return encoded, nil
}

// Field returns a top-level value.
func (d *Document) Field(name string) (any, bool) {
	value, ok := d.fields[name]
	return value, ok
}

// SetField writes a top-level value, creating it when absent.
func (d *Document) SetField(name string, value any) { d.fields[name] = value }

// Object returns a nested object field, or nil when it is absent or not an object.
func (d *Document) Object(name string) map[string]any {
	value, ok := d.fields[name]
	if !ok {
		return nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	return object
}

// SetObject writes a nested object field.
func (d *Document) SetObject(name string, value map[string]any) { d.fields[name] = value }

// StringField reads a string field from a nested object.
func StringField(object map[string]any, name string) string {
	if object == nil {
		return ""
	}
	text, _ := object[name].(string)
	return text
}

// BoolField reads a boolean field from a nested object.
func BoolField(object map[string]any, name string) bool {
	if object == nil {
		return false
	}
	value, _ := object[name].(bool)
	return value
}

// StringList reads a string list, tolerating absent and non-list values. A
// non-list value is reported so a caller can refuse rather than overwrite it.
func StringList(object map[string]any, name string) (values []string, ok bool) {
	if object == nil {
		return nil, true
	}
	raw, present := object[name]
	if !present || raw == nil {
		return nil, true
	}
	list, isList := raw.([]any)
	if !isList {
		return nil, false
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		text, isString := item.(string)
		if !isString {
			return nil, false
		}
		out = append(out, text)
	}
	return out, true
}

// ToAnyList converts strings for storage in a decoded JSON document.
func ToAnyList(values []string) []any {
	out := make([]any, len(values))
	for index, value := range values {
		out[index] = value
	}
	return out
}

// MergeUnique appends wanted entries that are not already present, comparing
// case-insensitively the way Windows matches the bypass list. It never removes
// or rewrites an existing entry.
func MergeUnique(existing, wanted []string) (merged []string, added []string) {
	seen := make(map[string]bool, len(existing)+len(wanted))
	merged = make([]string, 0, len(existing)+len(wanted))
	for _, value := range append(append([]string{}, existing...), wanted...) {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if seen[key] {
			continue
		}
		seen[key] = true
		merged = append(merged, trimmed)
	}
	for _, value := range wanted {
		key := strings.ToLower(strings.TrimSpace(value))
		found := false
		for _, current := range existing {
			if strings.ToLower(strings.TrimSpace(current)) == key {
				found = true
				break
			}
		}
		if !found {
			added = append(added, strings.TrimSpace(value))
		}
	}
	return merged, added
}

// SplitBypass splits a Windows ProxyOverride value into entries.
func SplitBypass(value string) []string {
	parts := strings.Split(value, ";")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// JoinBypass joins entries the way Windows expects, keeping <local> last
// because that token means "no dotless host names" and reads best at the end.
func JoinBypass(entries []string) string {
	merged, _ := MergeUnique(nil, entries)
	var local bool
	rest := make([]string, 0, len(merged))
	for _, entry := range merged {
		if strings.EqualFold(entry, "<local>") {
			local = true
			continue
		}
		rest = append(rest, entry)
	}
	if local {
		rest = append(rest, "<local>")
	}
	return strings.Join(rest, ";")
}

// Fingerprint is a stable description of a file's current content. Revision
// checks compare this value rather than timestamps, so a rewrite that changes
// nothing is not mistaken for an edit.
func Fingerprint(raw []byte) string {
	return fmt.Sprintf("%d:%s", len(raw), shortHash(raw))
}
