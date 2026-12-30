package main

import (
	"context"
	_ "embed"
	"os"
	"os/signal"
	"syscall"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/internal/cli"
)

// version is set when a release is built (-ldflags "-X main.version=...").
var version = "dev"

//go:embed LICENSE
var license string

func main() {
	// An interrupt cancels the work in hand, so a command can clean up
	// after itself before the process exits.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	rt, err := toolkit.NewRuntime()
	if err != nil {
		os.Exit(1)
	}

	err = cli.Run(ctx, rt, cli.Build{Version: version, License: license}, os.Args[1:])
	stop()
	if err != nil {
		os.Exit(1)
	}
}
