// Command memoh runs tools delegated to the current terminal.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/felinics/memoh/v2/cli/toolclient"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := toolclient.RunRoot(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
