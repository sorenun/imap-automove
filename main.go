// Command imap-automove moves newly arrived messages from one IMAP mailbox to
// another.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/sorenun/imap-automove/internal/config"
	"github.com/sorenun/imap-automove/internal/health"
	"github.com/sorenun/imap-automove/internal/mailbox"
	"github.com/sorenun/imap-automove/internal/mover"
)

const operationTimeout = time.Minute

func main() {
	dryRun := flag.Bool("dry-run", false, "log what would be moved without changing any mailbox")
	flag.Parse()
	if flag.NArg() > 0 {
		_, _ = fmt.Fprintln(os.Stderr, "unexpected argument:", flag.Arg(0))
		os.Exit(2)
	}
	os.Exit(run(*dryRun))
}

func run(dryRun bool) int {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	cfg, err := config.Load(os.Getenv)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "invalid configuration:\n%v\n", err)
		return 1
	}
	for _, w := range cfg.Warnings {
		log.Warn(w)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	reporter := health.New(cfg.HealthUpURL, cfg.HealthDownURL, log)
	defer reporter.Close()

	m := mover.New(mover.Options{
		Mode:                cfg.Mode,
		Domains:             cfg.Domains,
		AuthServers:         cfg.AuthServers,
		CheckForwardedDMARC: cfg.CheckForwardedDMARC,
		Lookback:            cfg.Lookback,
		MaxAge:              cfg.MaxAge,
		DryRun:              dryRun,
		Report:              reporter.Report,
		Log:                 log,
		Connect: func(ctx context.Context) (mover.Session, error) {
			c, err := mailbox.Connect(ctx, mailbox.Options{
				Host: cfg.Host, Port: cfg.Port,
				Username: cfg.Username, Password: cfg.Password,
				Source: cfg.SourceMailbox, Target: cfg.TargetMailbox,
				Timeout: operationTimeout,
			})
			if err != nil {
				return nil, err
			}
			return c, nil
		},
	})
	log.Info("starting", "source", cfg.SourceMailbox, "target", cfg.TargetMailbox, "mode", string(cfg.Mode), "dry_run", dryRun)
	if err := m.Run(ctx); err != nil {
		log.Error("cannot continue", "error", err)
		return 1
	}
	log.Info("stopped")
	return 0
}
