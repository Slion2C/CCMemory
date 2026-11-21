package command

import (
	"fmt"
	"os"
	"reflect"
	"sync"
	"testing"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "--help" && os.Getenv("AGENTREPO_HELP_FIXTURE") != "" {
		fmt.Println(os.Getenv("AGENTREPO_HELP_FIXTURE"))
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestManagedCodexUsesForegroundOnlyWhenSupported(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, help string
		supported  bool
	}{
		{"current", "Options:\n  --no-daemon\nRun without the shared background server", true},
		{"older", "Options:\n  --no-alt-screen", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			managedHelpCache = sync.Map{}
			t.Setenv("AGENTREPO_HELP_FIXTURE", tc.help)
			for _, args := range [][]string{{}, {"resume", "11111111-1111-4111-8111-111111111111"}} {
				want := append([]string{}, args...)
				if tc.supported {
					want = append([]string{"--no-daemon"}, want...)
				}
				if got := ManagedArgs(codexCLI, exe, args); !reflect.DeepEqual(got, want) {
					t.Fatalf("got %v want %v", got, want)
				}
				if got := ManagedArgs(claudeCLI, exe, args); !reflect.DeepEqual(got, args) {
					t.Fatalf("changed Claude arguments: %v", got)
				}
			}
		})
	}
}
