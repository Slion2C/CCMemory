package main

import (
	"bytes"
	"encoding/json"
	"io"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func setReleaseMetadata(t *testing.T, version, commit, buildTime, sourceState, frontendSHA256 string) {
	t.Helper()
	oldVersion, oldCommit := releaseVersion, releaseCommit
	oldBuildTime, oldSourceState := releaseBuildTime, releaseSourceState
	oldFrontend := releaseFrontendSHA256
	t.Cleanup(func() {
		releaseVersion, releaseCommit = oldVersion, oldCommit
		releaseBuildTime, releaseSourceState = oldBuildTime, oldSourceState
		releaseFrontendSHA256 = oldFrontend
	})
	releaseVersion, releaseCommit = version, commit
	releaseBuildTime, releaseSourceState = buildTime, sourceState
	releaseFrontendSHA256 = frontendSHA256
}

func TestVersionDefaultMetadataAndJSONKeys(t *testing.T) {
	setReleaseMetadata(t, "dev", "unknown", "unknown", "unknown", "unknown")
	var out bytes.Buffer
	handled, err := handleVersion([]string{"--version", "--json"}, &out)
	if !handled || err != nil {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	var got map[string]string
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"version":         "dev",
		"commit":          "unknown",
		"build_time":      "unknown",
		"source_state":    "unknown",
		"go_version":      runtime.Version(),
		"os":              runtime.GOOS,
		"arch":            runtime.GOARCH,
		"frontend_sha256": "unknown",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("version JSON=%v want=%v", got, want)
	}
	if strings.Count(out.String(), "\n") != 1 || !strings.HasSuffix(out.String(), "\n") {
		t.Fatal("JSON version output must be one newline-terminated record")
	}
}

func TestVersionInjectedMetadataAndRuntimeFields(t *testing.T) {
	commit := strings.Repeat("b", 40)
	frontend := strings.Repeat("a", 64)
	setReleaseMetadata(t, "v1.2.3", commit, "2026-11-06T07:00:00Z", "clean", frontend)
	t.Setenv("AGENTREPO_ADMIN_PASSWORD", "unrelated-secret")
	var out bytes.Buffer
	handled, err := handleVersion([]string{"--version", "--json"}, &out)
	if !handled || err != nil {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	var got versionInfo
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := versionInfo{
		Version:        "v1.2.3",
		Commit:         commit,
		BuildTime:      "2026-11-06T07:00:00Z",
		SourceState:    "clean",
		GoVersion:      runtime.Version(),
		OS:             runtime.GOOS,
		Arch:           runtime.GOARCH,
		FrontendSHA256: frontend,
	}
	if got != want || currentVersion() != want {
		t.Fatalf("injected version=%+v want=%+v", got, want)
	}
	if strings.Contains(out.String(), "unrelated-secret") {
		t.Fatal("version output included unrelated environment credentials")
	}
}

func TestVersionHumanOutputIsOnePhysicalLine(t *testing.T) {
	setReleaseMetadata(t, "v1.2.3\nforged-line", "commit\tvalue", "time\rvalue", "dirty\x1b[31m", "hash\"value")
	var out bytes.Buffer
	handled, err := handleVersion([]string{"--version"}, &out)
	if !handled || err != nil {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	value := out.String()
	if !strings.HasPrefix(value, "agentrepo version=") || strings.Count(value, "\n") != 1 || !strings.HasSuffix(value, "\n") {
		t.Fatalf("human output must remain one physical line: %q", value)
	}
	if strings.ContainsAny(strings.TrimSuffix(value, "\n"), "\r\t\x1b") {
		t.Fatal("human metadata contained unescaped terminal control characters")
	}
	for _, fragment := range []string{"v1.2.3\\nforged-line", "commit=", "build_time=", "source_state=", "go_version=", "os=", "arch=", "frontend_sha256="} {
		if !strings.Contains(value, fragment) {
			t.Fatalf("human output is missing %q", fragment)
		}
	}
}

func TestVersionDispatcherNeverStartsApplication(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		code int
	}{
		{name: "human", args: []string{"--version"}},
		{name: "json", args: []string{"--version", "--json"}},
		{name: "unknown option", args: []string{"--version", "--other"}, code: 2},
		{name: "normal startup extra", args: []string{"--version", "hub"}, code: 2},
		{name: "duplicate json", args: []string{"--version", "--json", "--json"}, code: 2},
		{name: "json assignment", args: []string{"--version", "--json=true"}, code: 2},
		{name: "sensitive extra", args: []string{"--version", "--json", "do-not-echo-secret"}, code: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			called := false
			got := dispatchEntry(test.args, &out, &errOut, func([]string) int {
				called = true
				return 99
			})
			if called || got != test.code {
				t.Fatalf("startup called=%v code=%d want=%d", called, got, test.code)
			}
			if test.code == 0 {
				if out.Len() == 0 || errOut.Len() != 0 {
					t.Fatal("successful version must write only stdout")
				}
			} else if out.Len() != 0 || !strings.Contains(errOut.String(), "agentrepo --version [--json]") {
				t.Fatal("invalid global version must return usage on stderr without metadata")
			}
			if strings.Contains(errOut.String(), "do-not-echo-secret") {
				t.Fatal("version error echoed unsupported input")
			}
		})
	}
}

func TestVersionDispatcherWorksWithoutHomeConfiguration(t *testing.T) {
	for _, name := range []string{"HOME", "USERPROFILE", "HOMEDRIVE", "HOMEPATH"} {
		t.Setenv(name, "")
	}
	for _, args := range [][]string{{"--version"}, {"--version", "--json"}} {
		var out, errOut bytes.Buffer
		code := dispatchEntry(args, &out, &errOut, func([]string) int {
			t.Fatal("normal startup must not run for a global version query")
			return 99
		})
		if code != 0 || errOut.Len() != 0 || out.Len() == 0 {
			t.Fatalf("code=%d stderr=%q", code, errOut.String())
		}
	}
}

func TestNonVersionArgumentsArePassedUnchanged(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{},
		{"hub", "--version"},
		{"runner", "--device-name", "--version"},
		{"__terminal", "--version"},
		{"--port", "7433"},
		{"--version=true"},
		{"--json", "--version"},
	} {
		var before []string
		if args != nil {
			before = make([]string, len(args))
			copy(before, args)
		}
		var out, errOut bytes.Buffer
		calls := 0
		code := dispatchEntry(args, &out, &errOut, func(got []string) int {
			calls++
			if !reflect.DeepEqual(got, before) || (len(got) > 0 && &got[0] != &args[0]) {
				t.Fatalf("startup did not receive the original args: got=%v want=%v", got, before)
			}
			return 37
		})
		if calls != 1 || code != 37 || out.Len() != 0 || errOut.Len() != 0 || !reflect.DeepEqual(args, before) {
			t.Fatalf("dispatch changed normal arguments or outputs: args=%v calls=%d code=%d", args, calls, code)
		}
	}
}

func TestSubcommandVersionIsNotRegisteredAsAFlag(t *testing.T) {
	if _, err := parseArgsOutput([]string{"hub", "--version"}, io.Discard); err == nil || !strings.Contains(err.Error(), "version") {
		t.Fatalf("hub --version must remain an invalid subcommand flag, got %v", err)
	}
}

type versionFailedWriter struct{}

func (versionFailedWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestVersionOutputFailureNeverStartsApplication(t *testing.T) {
	for _, args := range [][]string{{"--version"}, {"--version", "--json"}} {
		var errOut bytes.Buffer
		code := dispatchEntry(args, versionFailedWriter{}, &errOut, func([]string) int {
			t.Fatal("failed version output must not start the application")
			return 99
		})
		if code != 2 || !strings.Contains(errOut.String(), io.ErrClosedPipe.Error()) {
			t.Fatalf("code=%d stderr=%q", code, errOut.String())
		}
	}
}
