package main

import (
	"bytes"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/storage/sqlite"
)

func TestMigrateRejectsInvalidArgumentsWithoutCreatingPaths(t *testing.T) {
	for _, scenario := range []string{"unsupported-from", "missing-from", "missing-data", "missing-backup", "blank-data", "blank-backup", "positional", "positional-before-flags", "unknown-flag"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			data, backup := filepath.Join(root, "missing-data"), filepath.Join(root, "backup")
			args := []string{"--from", "pr72-rc", "--data-dir", data, "--backup", backup}
			switch scenario {
			case "unsupported-from":
				args[1] = "unknown"
			case "missing-from":
				args = args[2:]
			case "missing-data":
				args = append(args[:2], args[4:]...)
			case "missing-backup":
				args = args[:4]
			case "blank-data":
				args[3] = " \t"
			case "blank-backup":
				args[5] = " \t"
			case "positional":
				args = append(args, "unexpected")
			case "positional-before-flags":
				args = append([]string{"unexpected"}, args...)
			case "unknown-flag":
				args = append(args, "--unknown")
			}
			var out bytes.Buffer
			if err := runMigrate(args, &out); err == nil {
				t.Fatal("invalid migration arguments accepted")
			}
			if strings.Contains(out.String(), "迁移完成") || strings.Contains(out.String(), "无需迁移") {
				t.Fatalf("failure printed success: %s", &out)
			}
			entries, err := os.ReadDir(root)
			if err != nil || len(entries) != 0 {
				t.Fatalf("invalid command changed filesystem: %v, %v", entries, err)
			}
		})
	}
}

func TestMigrateHelpSucceedsWithoutAccessingSource(t *testing.T) {
	for _, helpFlag := range []string{"--help", "-h"} {
		t.Run(helpFlag, func(t *testing.T) {
			root := t.TempDir()
			var out bytes.Buffer
			if err := runMigrate([]string{"--data-dir", filepath.Join(root, "missing"), helpFlag}, &out); !errors.Is(err, flag.ErrHelp) {
				t.Fatalf("help should return flag.ErrHelp: %v", err)
			}
			for _, expected := range []string{"agentrepo migrate", "--from pr72-rc", "-backup", "-data-dir"} {
				if !strings.Contains(out.String(), expected) {
					t.Fatalf("help missing %q: %s", expected, &out)
				}
			}
			entries, err := os.ReadDir(root)
			if err != nil || len(entries) != 0 {
				t.Fatalf("help changed filesystem: %v, %v", entries, err)
			}
		})
	}
}

func TestMigrateMissingOfflineSourceDoesNotInitialize(t *testing.T) {
	for _, exists := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing-directory", true: "missing-database"}[exists], func(t *testing.T) {
			root := t.TempDir()
			data, backup := filepath.Join(root, "data"), filepath.Join(root, "backup")
			if exists {
				if err := os.Mkdir(data, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			var out bytes.Buffer
			if err := runMigrate([]string{"--from", "pr72-rc", "--data-dir", data, "--backup", backup}, &out); err == nil {
				t.Fatal("missing offline source accepted")
			}
			if _, err := os.Stat(backup); !os.IsNotExist(err) {
				t.Fatalf("backup created: %v", err)
			}
			if !exists {
				if _, err := os.Stat(data); !os.IsNotExist(err) {
					t.Fatalf("missing data directory initialized: %v", err)
				}
			} else {
				entries, err := os.ReadDir(data)
				if err != nil || len(entries) != 0 {
					t.Fatalf("missing database initialized or locked: %v, %v", entries, err)
				}
			}
		})
	}
}

func TestMigrateMergedDatabaseReportsNoop(t *testing.T) {
	data := t.TempDir()
	store, err := sqlite.Open(filepath.Join(data, "hub", "agentrepo.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(t.TempDir(), "backup")
	var out bytes.Buffer
	if err := runMigrate([]string{"--from", "pr72-rc", "--data-dir", data, "--backup", backup}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "无需迁移：历史为 merged") {
		t.Fatalf("unexpected result: %s", &out)
	}
	if _, err := os.Stat(backup); !os.IsNotExist(err) {
		t.Fatalf("no-op created backup: %v", err)
	}
}
