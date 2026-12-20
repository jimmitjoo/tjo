package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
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
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	return runNormalIn(root, os.Stdout, os.Stderr, exec.LookPath, func() error {
		cmd := exec.Command("go", "run", ".")
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		cmd.Stdin = os.Stdin
		return cmd.Run()
	})
}

// runNormalIn builds root's CSS once and then starts the app with start. A
// failed CSS build, or none to build it with, is printed and the app starts
// anyway (#398).
func runNormalIn(root string, stdout, stderr io.Writer, lookPath func(string) (string, error), start func() error) error {
	ok, err := buildTailwind(context.Background(), root, stdout, stderr, lookPath)
	switch {
	case err != nil:
		fmt.Fprintf(stderr, "CSS build failed: %v\n", err)
	case !ok:
		if _, statErr := os.Stat(filepath.Join(root, tailwindInput)); statErr == nil {
			fmt.Fprintln(stderr, tailwindHint)
		}
	}
	return start()
}

func runWithWatch() error {
	color.Green("Starting development server with built-in watcher...")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	// Tailwind --watch beside the app, for the whole session (#398).
	stopCSS := startTailwindWatch(ctx, root, os.Stdout, os.Stderr, exec.LookPath, defaultWatchGracePeriod)
	defer stopCSS()
	// Leave stdin nil: the child runs in its own process group (Setpgid), so
	// inheriting the controlling terminal's stdin would trigger SIGTTIN if it
	// ever tried to read from stdin.
	return watchRun(ctx, watchConfig{
		stdout: os.Stdout,
		stderr: os.Stderr,
	})
}
