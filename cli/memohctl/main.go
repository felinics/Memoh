// Command memohctl manages a customer's Memoh account and teams.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/felinics/memoh/v2/cli/memohcli"
)

var version = "dev"

func run() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	app := memohcli.NewApp(memohcli.WithVersion(version))
	return app.Run(ctx, os.Args[1:])
}

func main() {
	os.Exit(run())
}
