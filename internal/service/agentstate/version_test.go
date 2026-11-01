package agentstate

import "testing"

func TestParseVersion(t *testing.T) {
	cases := []struct {
		raw  string
		want Version
		ok   bool
	}{
		{"2.1.316 (Claude Code)", Version{2, 1, 316}, true},
		{"claude 2.1.296", Version{2, 1, 296}, true},
		{"2.2.0", Version{2, 2, 0}, true},
		{"no version", Version{}, false},
		{"2.1", Version{}, false},
		{"1.2.3.4", Version{1, 2, 3}, true},
		{"build 2024.11.1", Version{2024, 11, 1}, true},
		{"2..1", Version{}, false},
	}
	for _, tc := range cases {
		got, ok := ParseVersion(tc.raw)
		if ok != tc.ok || got != tc.want {
			t.Errorf("ParseVersion(%q) = %+v, %v; want %+v, %v", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

func TestVersionCompareAndSupportedRange(t *testing.T) {
	if (Version{2, 1, 295}).Compare(Version{2, 1, 296}) >= 0 {
		t.Fatal("2.1.295 must sort before 2.1.296")
	}
	if (Version{2, 2, 0}).Compare(Version{2, 1, 999}) <= 0 {
		t.Fatal("minor version must dominate patch")
	}
	if SupportedVersion(Version{2, 1, 295}) {
		t.Fatal("2.1.295 is below the locked range")
	}
	if !SupportedVersion(Version{2, 1, 296}) || !SupportedVersion(Version{2, 1, 316}) {
		t.Fatal("lower bound and verified build must be supported")
	}
	if SupportedVersion(Version{2, 2, 0}) || SupportedVersion(Version{3, 0, 0}) {
		t.Fatal("2.2.0 is an exclusive upper bound")
	}
	verified := Version{2, 1, 316}
	if verified.String() != "2.1.316" {
		t.Fatalf("String = %q", verified.String())
	}
}
