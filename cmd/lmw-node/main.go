// Command lmw-node runs the Local Model Works node agent: it enrolls with
// the controller, keeps the control session alive, runs managed workload
// containers, and listens for peer artifact transfers.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/jj-link/local-model-works/internal/node"
	"github.com/jj-link/local-model-works/internal/config"
	"github.com/jj-link/local-model-works/internal/runtime"
)

// Version and Commit are stamped at build time.
var (
	Version = "dev"
	Commit  = "none"
)

func main() {
	if handled, err := runtime.RunUpstreamWorker(os.Args[1:]); handled {
		if err != nil {
			log.Print(err)
			os.Exit(1)
		}
		return
	}
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "run":
		if err := run(); err != nil {
			log.Fatalf("lmw-node: %v", err)
		}
	case "install":
		if err := install(os.Args[2:], os.Stdout); err != nil {
			log.Fatalf("lmw-node install: %v", err)
		}
	case "version", "--version":
		fmt.Printf("lmw-node %s (%s)\n", Version, Commit)
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: lmw-node <run|install|version>")
	os.Exit(2)
}

func run() error {
	cfg, err := config.LoadNode()
	if err != nil {
		return err
	}
	rt, err := runtime.NewDocker(cfg.DockerSocket)
	if err != nil {
		return fmt.Errorf("docker runtime: %w", err)
	}
	rt, err = runtime.WithUpstream(rt, cfg.StateRoot, cfg.UpstreamExecution)
	if err != nil {
		return fmt.Errorf("upstream runtime: %w", err)
	}
	a := node.New(cfg, Version, Commit, rt, nil)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return a.Run(ctx)
}
