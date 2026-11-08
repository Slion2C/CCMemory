package lineage

import "testing"

func TestLiveStatusAcceptsQuotaAsFixedEnum(t *testing.T) {
	if !validDiagnostic(LiveChannelDiagnostic{Pending: "unacknowledged", ErrorCode: "quota"}) {
		t.Fatal("known quota code was rejected")
	}
	for _, code := range []string{"quota: 429 /private/path", "Quota", "quota 60", "服务端限流（HTTP 429），请稍后重试"} {
		if validDiagnostic(LiveChannelDiagnostic{Pending: "unacknowledged", ErrorCode: code}) {
			t.Fatalf("raw or variant code %q became a diagnostic code", code)
		}
	}
}
