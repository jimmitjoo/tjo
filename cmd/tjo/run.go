package main

import (
	"context"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"github.com/fatih/color"
)

func doRun(watch bool) error {
	if watch {
		return runWithWatch()
	}
	return runNormal()
}

func runNormal() error {
	cmd := exec.Command("go", "run", ".")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	return cmd.Run()
}

func runWithWatch() error {
	color.Green("Starting development server with built-in watcher...")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Leave stdin nil: the child runs in its own process group (Setpgid), so
	// inheriting the controlling terminal's stdin would trigger SIGTTIN if it
	// ever tried to read from stdin.
	return watchRun(ctx, watchConfig{
		stdout: os.Stdout,
		stderr: os.Stderr,
	})
}
