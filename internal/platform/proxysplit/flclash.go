package proxysplit

import (
	"bytes"
	"errors"
	"fmt"
)

// FlClashDocument is shared_preferences.json. Its top level is a JSON object
// whose "flutter.config" value is a second JSON document stored as a string, so
// every edit has to round-trip through that nested encoding.
type FlClashDocument struct {
	outer *Document
	inner *Document
}

// ErrUnknownLayout means the file exists but is not the layout this build was
// verified against. Callers must show the layout problem rather than guess.
var ErrUnknownLayout = errors.New("配置布局与已验证版本不一致")

// ParseFlClash parses the client's preference file.
func ParseFlClash(raw []byte) (*FlClashDocument, error) {
	outer, err := ParseDocument(raw)
	if err != nil {
		return nil, err
	}
	encoded, ok := outer.Field("flutter.config")
	if !ok {
		return nil, fmt.Errorf("%w：缺少 flutter.config", ErrUnknownLayout)
	}
	text, ok := encoded.(string)
	if !ok {
		return nil, fmt.Errorf("%w：flutter.config 不是字符串", ErrUnknownLayout)
	}
	inner, err := ParseDocument([]byte(text))
	if err != nil {
		return nil, err
	}
	return &FlClashDocument{outer: outer, inner: inner}, nil
}

// Bytes re-encodes both levels, leaving unknown fields and number literals as
// they were decoded.
func (d *FlClashDocument) Bytes() ([]byte, error) {
	inner, err := d.inner.Bytes()
	if err != nil {
		return nil, err
	}
	d.outer.SetField("flutter.config", string(inner))
	return d.outer.Bytes()
}

// BypassDomains reads networkProps.bypassDomain. ok is false when the field
// exists but is not a list of strings; the caller then refuses to touch it.
func (d *FlClashDocument) BypassDomains() (values []string, ok bool) {
	return StringList(d.inner.Object("networkProps"), "bypassDomain")
}

// HasNetworkProps reports whether the layout has the object this feature edits.
func (d *FlClashDocument) HasNetworkProps() bool {
	return d.inner.Object("networkProps") != nil
}

// MergeBypass appends the wanted domains and reports which ones were added.
func (d *FlClashDocument) MergeBypass(wanted []string) (added []string, err error) {
	network := d.inner.Object("networkProps")
	if network == nil {
		return nil, fmt.Errorf("%w：缺少 networkProps", ErrUnknownLayout)
	}
	existing, ok := StringList(network, "bypassDomain")
	if !ok {
		return nil, fmt.Errorf("%w：bypassDomain 不是字符串列表", ErrUnknownLayout)
	}
	merged, added := MergeUnique(existing, wanted)
	if len(added) == 0 {
		return nil, nil
	}
	network["bypassDomain"] = ToAnyList(merged)
	return added, nil
}

// Mode reports whether the client's own settings turn on TUN, which takes the
// traffic path out of this feature's control.
func (d *FlClashDocument) Mode() ProxyMode {
	if patch := d.inner.Object("patchClashConfig"); patch != nil {
		if tun, ok := patch["tun"].(map[string]any); ok && tun != nil && BoolField(tun, "enable") {
			return ModeTUN
		}
	}
	if vpn := d.inner.Object("vpnProps"); vpn != nil && BoolField(vpn, "enable") {
		return ModeTUN
	}
	return ModeSystemProxy
}

// ClaimsSystemProxy reports whether the client's own toggle says it owns the
// Windows system proxy.
func (d *FlClashDocument) ClaimsSystemProxy() bool {
	if network := d.inner.Object("networkProps"); network != nil && BoolField(network, "systemProxy") {
		return true
	}
	if vpn := d.inner.Object("vpnProps"); vpn != nil && BoolField(vpn, "systemProxy") {
		return true
	}
	return false
}

// VerifyFlClashLayout reports the concrete layout problem, or empty when the
// file matches what this build was tested against.
func VerifyFlClashLayout(raw []byte) string {
	document, err := ParseFlClash(raw)
	if err != nil {
		if errors.Is(err, ErrUnknownLayout) {
			return err.Error()
		}
		return "配置无法解析：" + err.Error()
	}
	if !document.HasNetworkProps() {
		return "配置缺少 networkProps"
	}
	if _, ok := document.BypassDomains(); !ok {
		return "bypassDomain 不是字符串列表，本版本不会覆盖它"
	}
	return ""
}

// decodeFlClashBypass is a test helper that returns the effective list.
func decodeFlClashBypass(raw []byte) ([]string, error) {
	document, err := ParseFlClash(raw)
	if err != nil {
		return nil, err
	}
	values, ok := document.BypassDomains()
	if !ok {
		return nil, errors.New("bypassDomain 不是字符串列表")
	}
	return values, nil
}

// hasLine breaks a byte slice into lines for the tests that compare documents.
func hasLine(raw, line []byte) bool {
	for _, candidate := range bytes.Split(raw, []byte("\n")) {
		if bytes.Equal(bytes.TrimSpace(candidate), line) {
			return true
		}
	}
	return false
}
