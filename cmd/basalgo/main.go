// Command basalgo is the whole product in one binary: `api`, `worker` and `migrate` run as
// separate processes from the same image, so they can never disagree on the version.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/chetto1983/basalgo/internal/app"
	"github.com/chetto1983/basalgo/internal/config"
	"github.com/chetto1983/basalgo/internal/logging"
)

var version = "dev" // set by -ldflags

func main() {
	commands := map[string]func(context.Context, config.Config) error{
		"api": app.API, "worker": app.Worker, "migrate": app.Migrate,
	}
	if len(os.Args) != 2 || commands[os.Args[1]] == nil {
		fmt.Fprintln(os.Stderr, "usage: basalgo api|worker|migrate")
		os.Exit(2)
	}
	name := os.Args[1]
	slog.SetDefault(logging.New(os.Stderr).With("process", name, "version", version))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := config.FromEnv()
	if err == nil {
		err = commands[name](ctx, cfg)
	}
	if err != nil {
		slog.Error("exit", "error", err)
		os.Exit(1)
	}
}
