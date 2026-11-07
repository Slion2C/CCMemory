package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"agentrepo/internal/app"
)

// runMigrate handles `agentrepo migrate --from pr72-rc --data-dir <dir> --backup <path>`. It runs
// offline under the data-dir lock and never opens the database through normal startup migration.
func runMigrate(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	fs.SetOutput(out)
	fs.Usage = func() {
		fmt.Fprintln(out, "用法：agentrepo migrate --from pr72-rc --data-dir <目录> --backup <新目录>")
		fs.PrintDefaults()
	}
	from := fs.String("from", "", "源历史，目前仅支持 pr72-rc")
	dataDir := fs.String("data-dir", "", "数据目录")
	backup := fs.String("backup", "", "备份目录（必须不存在）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("migrate 不接受位置参数：%q", fs.Args())
	}
	if *from != "pr72-rc" {
		return errors.New("--from 必须为 pr72-rc")
	}
	if strings.TrimSpace(*dataDir) == "" || strings.TrimSpace(*backup) == "" {
		return errors.New("需要 --data-dir 和 --backup")
	}
	rep, err := app.MigratePR72(context.Background(), *dataDir, *backup)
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
