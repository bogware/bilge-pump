// Command bilge-pump is the bilge-pump CLI: backup, restore, verification and the
// server for VCS platforms.
//
// The binary also serves as its own git askpass helper: when git invokes it
// with the askpass environment set, it prints the requested credential and
// exits without starting the CLI.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/bogware/bilge-pump/internal/cli"
	"github.com/bogware/bilge-pump/internal/gitx"

	// Register providers, storage backends and formats.
	_ "github.com/bogware/bilge-pump/internal/format/all"
	_ "github.com/bogware/bilge-pump/internal/provider/all"
	_ "github.com/bogware/bilge-pump/internal/storage/all"
)

func main() {
	if gitx.AskpassMain() {
		os.Exit(0)
	}
	ctx, cancel := context.WithCancel(context.Background())
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigs
		fmt.Fprintln(os.Stderr, "\nInterrupted: stopping gracefully (press Ctrl+C again to force exit)...")
		cancel()
		<-sigs
		fmt.Fprintln(os.Stderr, "Forced exit.")
		os.Exit(130)
	}()
	code := cli.Execute(ctx, hooks())
	cancel()
	os.Exit(code)
}
