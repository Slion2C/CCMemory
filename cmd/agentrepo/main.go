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
	// Internal worker entry: `agentrepo __terminal <launch-spec>`. The service
	// starts this in its own native console; it is not a user-facing command.
	if len(os.Args) >= 2 && os.Args[1] == "__terminal" {
		if len(os.Args) != 3 {
			fmt.Fprintln(os.Stderr, "内部终端 Worker 参数错误")
			os.Exit(1)
		}
		if err := worker.Run(os.Args[2]); err != nil {
			log.Print(err)
			os.Exit(1)
		}
		return
	}

	if len(os.Args) >= 2 && os.Args[1] == "migrate" {
		if err := runMigrate(os.Args[2:], os.Stderr); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return
			}
			log.Fatal(err)
		}
		return
	}

	cfg, err := parseArgs(os.Args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		log.Fatal(err)
	}
	ctx, stop := app.NotifyContext(context.Background())
	defer stop()
	if err := app.Run(ctx, cfg); err != nil {
		log.Fatal(err)
	}
}
