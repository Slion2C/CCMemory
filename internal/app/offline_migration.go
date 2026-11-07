package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"agentrepo/internal/storage/sqlite"
)

// MigrationReport describes an offline migration without exposing storage types
// to the command layer.
type MigrationReport struct {
	Changed bool
	Shape   string
	Backup  string
}

// MigratePR72 composes the explicit offline migration. It never resolves native
// homes or starts normal database migration. Preflight precedes the storage
// lock, whose directory-creating behavior is inappropriate for a missing source.
func MigratePR72(ctx context.Context, dataDir, backupPath string) (MigrationReport, error) {
	if strings.TrimSpace(dataDir) == "" || strings.TrimSpace(backupPath) == "" {
		return MigrationReport{}, errors.New("需要 --data-dir 和 --backup")
	}
	if err := ctx.Err(); err != nil {
		return MigrationReport{}, err
	}
	info, err := os.Stat(dataDir)
	if err != nil {
		return MigrationReport{}, fmt.Errorf("源数据目录不可用：%w", err)
	}
	if !info.IsDir() {
		return MigrationReport{}, errors.New("源数据目录不是目录")
	}
	info, err = os.Lstat(filepath.Join(dataDir, "hub", "agentrepo.db"))
	if err != nil {
		return MigrationReport{}, fmt.Errorf("源数据库不可用：%w", err)
	}
	if !info.Mode().IsRegular() {
		return MigrationReport{}, errors.New("源数据库不是普通文件")
	}
	report, err := sqlite.MigratePR72(ctx, dataDir, backupPath)
	return MigrationReport{Changed: report.Changed, Shape: report.Shape, Backup: report.Backup}, err
}
