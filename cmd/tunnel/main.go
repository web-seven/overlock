//go:build linux

// Command overlock-tunnel connects remote nodes to the cluster. It is part of
// the operator image and runs on both sides:
//
//	overlock-tunnel gateway -config FILE          on local nodes, in a DaemonSet
//	overlock-tunnel install DIR                   copies itself, for the next two
//	overlock-tunnel run -config FILE COMMAND...   on a remote node, then runs K3s
//	overlock-tunnel apply -config FILE            updates a running remote node
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/web-seven/overlock/internal/tunnel"
)

// refreshInterval is how often the gateway restores its configuration and
// resolves the names of remote nodes again.
const refreshInterval = 30 * time.Second

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "overlock-tunnel:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: overlock-tunnel gateway|install|run|apply")
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	config := fs.String("config", "", "tunnel configuration file")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	switch args[0] {
	case "gateway":
		return gateway(*config, os.Getenv("NODE_NAME"))
	case "install":
		return install(fs.Arg(0))
	case "apply":
		return apply(*config)
	case "run":
		if fs.NArg() == 0 {
			return errors.New("run needs a command")
		}
		if err := apply(*config); err != nil {
			return err
		}
		return syscall.Exec(fs.Arg(0), fs.Args(), os.Environ())
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func apply(path string) error {
	var c tunnel.Config
	if err := tunnel.Load(path, &c); err != nil {
		return err
	}
	return tunnel.Apply(c)
}

// gateway keeps the tunnel of a local node configured. The interface outlives
// the process, so restarts do not interrupt the tunnel.
func gateway(path, node string) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	for {
		var c tunnel.Cluster
		if err := tunnel.Load(path, &c); err != nil {
			return err
		}
		if err := tunnel.ApplyCluster(node, c); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(refreshInterval):
		}
	}
}

// install copies the running binary into dir.
func install(dir string) error {
	if dir == "" {
		return errors.New("install needs a directory")
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	data, err := os.ReadFile(self)
	if err != nil {
		return err
	}
	// Replaced by rename, as a running binary cannot be written.
	target := filepath.Join(dir, "overlock-tunnel")
	if err := os.WriteFile(target+".tmp", data, 0o755); err != nil {
		return err
	}
	return os.Rename(target+".tmp", target)
}
