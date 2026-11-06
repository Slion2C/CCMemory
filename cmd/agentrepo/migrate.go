package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"agentrepo/internal/storage/sqlite"
)

// runMigrate handles `agentrepo migrate --from pr72-rc --data-dir <dir> --backup <path>`. It runs
// offline under the data-dir lock and never opens the database through normal startup migration.
func runMigrate(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	fs.SetOutput(out)
	from := fs.String("from", "", "源历史，目前仅支持 pr72-rc")
	dataDir := fs.String("data-dir", "", "数据目录")
	backup := fs.String("backup", "", "备份目录（必须不存在）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *from != "pr72-rc" {
		return errors.New("--from 必须为 pr72-rc")
	}
	rep, err := sqlite.MigratePR72(context.Background(), *dataDir, *backup)
	if err != nil {
		return err
	}
	if !rep.Changed {
		fmt.Fprintf(out, "无需迁移：历史为 %s，未写入。\n", rep.Shape)
		return nil
	}
	fmt.Fprintf(out, "迁移完成：源历史 %s，备份位于 %s。\n", rep.Shape, rep.Backup)
	return nil
}
