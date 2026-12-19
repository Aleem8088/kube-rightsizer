// Command kube-rightsizer recommends Kubernetes CPU and memory requests and
// limits from Prometheus usage history, with an estimated monthly saving.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/Aleem8088/kube-rightsizer/internal/cli"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr, cli.DefaultDeps(), version)
	stop()
	os.Exit(code)
}
