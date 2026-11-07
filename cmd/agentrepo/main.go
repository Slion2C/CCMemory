package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"

	app "agentrepo/internal/app"
	worker "agentrepo/internal/terminal/worker"
)

func main() {
	if code := dispatchEntry(os.Args[1:], os.Stdout, os.Stderr, runApplication); code != 0 {
		os.Exit(code)
	}
}

func runApplication(args []string) int {
	// Internal worker entry: `agentrepo __terminal <launch-spec>`. The service
	// starts this in its own native console; it is not a user-facing command.
	if len(args) >= 1 && args[0] == "__terminal" {
		if len(args) != 2 {
			fmt.Fprintln(os.Stderr, "内部终端 Worker 参数错误")
			return 1
		}
		if err := worker.Run(args[1]); err != nil {
			log.Print(err)
			return 1
		}
		return 0
	}

	// Offline PR #72 candidate conversion. It must not reach parseArgs, which
	// would otherwise treat `migrate` as an unknown startup argument.
	if len(args) >= 1 && args[0] == "migrate" {
		if err := runMigrate(args[1:], os.Stderr); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			log.Print(err)
			return 1
		}
		return 0
	}

	cfg, err := parseArgs(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		log.Print(err)
		return 1
	}
	ctx, stop := app.NotifyContext(context.Background())
	defer stop()
	if err := app.Run(ctx, cfg); err != nil {
		log.Print(err)
		return 1
	}
	return 0
}
