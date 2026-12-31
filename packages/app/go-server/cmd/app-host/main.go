// Command app-host runs multiple native NocoBase applications on one HTTP listener.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"nocobase.local/server/internal/apphost"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, args []string) (err error) {
	if len(args) == 1 && args[0] == "runtime-child" {
		ready := os.NewFile(3, "parent-ready")
		if ready == nil {
			return fmt.Errorf("runtime child requires a parent readiness pipe")
		}
		defer ready.Close()
		return apphost.RunChild(ctx, os.Stdin, ready)
	}
	cli := flag.NewFlagSet("app-host", flag.ContinueOnError)
	root := cli.String("root", ".", "host configuration and storage root")
	file := cli.String("config", "", "host YAML or JSON configuration path")
	if err := cli.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if cli.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q", cli.Arg(0))
	}
	cfg, err := apphost.LoadConfig(*root, *file)
	if err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	host, err := apphost.New(cfg, apphost.Options{Executable: executable})
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", cfg.Address())
	if err != nil {
		return err
	}
	defer listener.Close()
	var control net.Listener
	if cfg.Mode == "managed" {
		control, err = host.ControlListener()
		if err != nil {
			return err
		}
		defer apphost.ReleaseControl(control)
		defer control.Close()
	}
	defer func() { err = errors.Join(err, host.Close()) }()
	if err := host.Start(ctx); err != nil {
		return err
	}
	failures := make(chan error, 2)
	server := &http.Server{Handler: host, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second}
	go func() { failures <- server.Serve(listener) }()
	var management *http.Server
	if control != nil {
		management = &http.Server{Handler: http.HandlerFunc(host.ControlHTTP), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second}
		go func() { failures <- management.Serve(control) }()
	}
	log.Printf("App host listening on %s (%s)", listener.Addr(), cfg.Mode)
	if control != nil {
		log.Printf("Managed control socket at %s", cfg.ControlSocket)
	}
	select {
	case err = <-failures:
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
	case <-ctx.Done():
	}
	host.Drain()
	_ = listener.Close()
	if control != nil {
		_ = control.Close()
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if management != nil {
		if stopErr := management.Shutdown(shutdown); stopErr != nil {
			err = errors.Join(err, stopErr, management.Close())
		}
	}
	if stopErr := server.Shutdown(shutdown); stopErr != nil {
		err = errors.Join(err, stopErr, server.Close())
	}
	return err
}
