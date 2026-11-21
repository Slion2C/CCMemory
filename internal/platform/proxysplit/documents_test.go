package proxysplit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readSample(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read sample: %v", err)
	}
	return raw
}

func TestMergeUniqueDedupesCaseInsensitively(t *testing.T) {
	merged, added := MergeUnique([]string{"localhost", "127.*"}, []string{"*.ts.net", "127.*"})
	if strings.Join(added, ",") != "*.ts.net" {
		t.Fatalf("added = %v, want only *.ts.net", added)
	}
	if strings.Join(merged, ",") != "localhost,127.*,*.ts.net" {
		t.Fatalf("merged = %v", merged)
	}
	if _, added = MergeUnique([]string{"*.TS.NET"}, []string{"*.ts.net"}); len(added) != 0 {
		t.Fatalf("case-insensitive duplicate was added: %v", added)
	}
}

func TestJoinBypassKeepsLocalLast(t *testing.T) {
	joined := JoinBypass([]string{"*.ts.net", "<local>", "localhost", "<local>"})
	if joined != "*.ts.net;localhost;<local>" {
		t.Fatalf("joined = %q", joined)
	}
	if entries := SplitBypass(" a ; ;b "); strings.Join(entries, ",") != "a,b" {
		t.Fatalf("split = %v", entries)
	}
}

func TestFlClashMergePreservesUnknownFieldsAndNumbers(t *testing.T) {
	raw := readSample(t, "flclash-shared-prefs.json")
	document, err := ParseFlClash(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	added, err := document.MergeBypass(wantedEntries)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if strings.Join(added, ",") != DomainSuffix {
		t.Fatalf("added = %v", added)
	}
	encoded, err := document.Bytes()
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	// The nested document must still be a string, not an inlined object.
	var outer map[string]any
	if err := json.Unmarshal(encoded, &outer); err != nil {
		t.Fatalf("outer decode: %v", err)
	}
	innerText, ok := outer["flutter.config"].(string)
	if !ok {
		t.Fatal("flutter.config is no longer a string")
	}

	reparsed, err := ParseFlClash(encoded)
	if err != nil {
		t.Fatalf("reparse: %v", err)
	}
	bypass, ok := reparsed.BypassDomains()
	if !ok {
		t.Fatal("bypassDomain is no longer a string list")
	}
	if strings.Join(bypass, ",") != "localhost,127.*,192.168.*,"+DomainSuffix {
		t.Fatalf("bypass = %v", bypass)
	}

	// Number literals and unrelated settings survive byte-for-byte.
	if !strings.Contains(innerText, `"currentProfileId":379181249001951232`) {
		t.Fatalf("int64 id changed: %s", innerText)
	}
	if !strings.Contains(innerText, `"scale":1.25`) && !strings.Contains(innerText, `"scale":1.25`) {
		t.Fatalf("float literal changed: %s", innerText)
	}
	if !strings.Contains(innerText, `"fake-ip-filter":["*.lan"]`) {
		t.Fatalf("dns settings changed: %s", innerText)
	}
	if !strings.Contains(innerText, `"mixed-port":7890`) {
		t.Fatalf("mixed port changed: %s", innerText)
	}
	if !strings.Contains(innerText, `"appSettingProps"`) {
		t.Fatalf("unknown section dropped: %s", innerText)
	}
}

func TestFlClashRefusesNonListBypass(t *testing.T) {
	raw := []byte(`{"flutter.config":"{\"networkProps\":{\"bypassDomain\":\"localhost\"}}"}`)
	document, err := ParseFlClash(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, ok := document.BypassDomains(); ok {
		t.Fatal("a scalar bypassDomain must be reported as unreadable")
	}
	if _, err := document.MergeBypass(wantedEntries); err == nil {
		t.Fatal("merge must refuse a scalar bypassDomain")
	}
	if problem := VerifyFlClashLayout(raw); problem == "" {
		t.Fatal("layout check must report the scalar bypassDomain")
	}
}

func TestFlClashModeAndProxyClaim(t *testing.T) {
	raw := readSample(t, "flclash-shared-prefs.json")
	document, err := ParseFlClash(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if document.Mode() != ModeSystemProxy {
		t.Fatalf("mode = %s, want system-proxy", document.Mode())
	}
	if !document.ClaimsSystemProxy() {
		t.Fatal("sample claims the system proxy but was not detected")
	}
	tun := []byte(`{"flutter.config":"{\"networkProps\":{},\"patchClashConfig\":{\"tun\":{\"enable\":true}}}"}`)
	tunDocument, err := ParseFlClash(tun)
	if err != nil {
		t.Fatalf("parse tun: %v", err)
	}
	if tunDocument.Mode() != ModeTUN {
		t.Fatalf("mode = %s, want tun", tunDocument.Mode())
	}
}

func TestVergeMergeKeepsScalarStyleAndOtherKeys(t *testing.T) {
	raw := readSample(t, "verge-sample.yaml")
	document := ParseVerge(raw)
	custom, ok := document.BypassDomains()
	if !ok {
		t.Fatal("bypass list not readable")
	}
	if strings.Join(custom, ",") != "localhost,127.0.0.1,192.168.0.0/16" {
		t.Fatalf("custom = %v", custom)
	}
	if !document.DefaultBypass() {
		t.Fatal("use_default_bypass should be read as true")
	}
	added, err := document.MergeBypass(wantedEntries)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if strings.Join(added, ",") != DomainSuffix {
		t.Fatalf("added = %v", added)
	}
	encoded := string(document.Bytes())
	if !strings.Contains(encoded, `system_proxy_bypass: "localhost,127.0.0.1,192.168.0.0/16,*.ts.net"`) &&
		!strings.Contains(encoded, `system_proxy_bypass: "localhost","127.0.0.1","192.168.0.0/16","*.ts.net"`) {
		t.Fatalf("scalar style not preserved:\n%s", encoded)
	}
	for _, kept := range []string{"verge_mixed_port: 7897", "enable_tun_mode: false", "use_default_bypass: true", "clash_core: verge-mihomo"} {
		if !strings.Contains(encoded, kept) {
			t.Fatalf("unrelated key lost: %s\n%s", kept, encoded)
		}
	}
	if count := strings.Count(encoded, "system_proxy_bypass:"); count != 1 {
		t.Fatalf("bypass key duplicated: %d", count)
	}
}

func TestVergeFlowStyleAndDefaults(t *testing.T) {
	raw := []byte("system_proxy_bypass: [\"localhost\", \"10.0.0.0/8\"]\nuse_default_bypass: false\n")
	document := ParseVerge(raw)
	added, err := document.MergeBypass(wantedEntries)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if strings.Join(added, ",") != DomainSuffix {
		t.Fatalf("added = %v", added)
	}
	encoded := string(document.Bytes())
	if !strings.Contains(encoded, `["localhost", "10.0.0.0/8", "*.ts.net"]`) {
		t.Fatalf("flow style not preserved:\n%s", encoded)
	}
	// Defaults are off, so the effective list is only the custom entries.
	effective := document.EffectiveBypass()
	for _, entry := range effective {
		if entry == "127.*" {
			t.Fatalf("default entries leaked while use_default_bypass is false: %v", effective)
		}
	}
}

func TestVergeAutoWriteGate(t *testing.T) {
	if VergeAutoWriteAllowed("2.0.0") {
		t.Fatal("no Clash Verge Rev release is verified in this build")
	}
	VergeAutoWriteAllowed("2.0.0")
	saved := VerifiedVergeVersions
	VerifiedVergeVersions = map[string]bool{"2.0.0": true}
	defer func() { VerifiedVergeVersions = saved }()
	if !VergeAutoWriteAllowed("2.0.0") {
		t.Fatal("allow-listed version was refused")
	}
}
