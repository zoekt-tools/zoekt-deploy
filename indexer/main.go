package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runMain(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func runMain(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return errors.New("usage: zoekt-sync {index|serve|scip-dispatch}")
	}
	switch args[0] {
	case "index":
		return runIndexCLI(ctx)
	case "serve":
		return runServeCLI(ctx)
	case "scip-dispatch":
		return runSCIPDispatchCLI(ctx)
	default:
		return fmt.Errorf("unknown subcommand %q (expected index, serve, or scip-dispatch)", args[0])
	}
}
