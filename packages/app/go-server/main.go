package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"nocobase.local/server/internal/application"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/migration"
)

func main() {
	root := flag.String("root", ".", "Deployment directory containing dist and application configuration")
	check := flag.Bool("check", false, "Validate application configuration and exit")
	health := flag.Bool("healthcheck", false, "Probe the local application's health endpoint and exit")
	provision := flag.Bool("provision", false, "Apply database migrations and seeds without serving")
	preview := flag.Bool("upgrade-preview", false, "Print pending database tasks and checksum changes as JSON")
	repair := flag.Bool("upgrade-repair", false, "Apply the exact reviewed checksum changes supplied as JSON on stdin")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	mode := ""
	for _, option := range []struct {
		active bool
		name   string
	}{{*check, "check"}, {*health, "health"}, {*provision, "provision"}, {*preview, "preview"}, {*repair, "repair"}} {
		if option.active {
			if mode != "" {
				log.Fatal("maintenance flags are mutually exclusive")
			}
			mode = option.name
		}
	}
	if flag.NArg() != 0 {
		if mode != "" {
			log.Fatal("maintenance flags cannot be combined with application commands")
		}
		code, err := applicationCommand(ctx, *root, flag.Args(), os.Stdout, os.Stderr)
		if err != nil {
			log.Fatal(err)
		}
		if code != 0 {
			os.Exit(code)
		}
		return
	}
	if err := run(ctx, *root, mode, os.Stdin, os.Stdout); err != nil {
		log.Fatal(err)
	}
}

func probe(ctx context.Context, cfg config.Config) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	endpoint := "http://127.0.0.1:" + strconv.Itoa(cfg.Server.Port) + cfg.App.PublicBasePath + "/api/healthz"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	client := http.Client{Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var status struct{ OK bool }
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&status) != nil || !status.OK {
		return errors.New("application health check failed")
	}
	return nil
}

func run(ctx context.Context, root, mode string, in io.Reader, out io.Writer) (err error) {
	cfg, err := config.Load(config.Options{Root: root})
	if err != nil {
		return err
	}
	switch mode {
	case "health":
		return probe(ctx, cfg)
	case "check":
		return nil
	case "provision":
		return application.Provision(ctx, cfg)
	case "preview":
		result, err := application.PreviewUpgrade(ctx, cfg)
		if err != nil {
			return err
		}
		result.Connection = cfg.Database.Name
		return json.NewEncoder(out).Encode(result)
	case "repair":
		var approved migration.Preview
		dec := json.NewDecoder(io.LimitReader(in, 1<<20))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&approved); err != nil {
			return err
		}
		if approved.Connection != cfg.Database.Name {
			return errors.New("database connection changed after approval")
		}
		return application.RepairUpgrade(ctx, cfg, approved.Changes)
	}
	app, err := application.Start(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, app.Close()) }()
	listener, err := net.Listen("tcp", net.JoinHostPort(cfg.Server.Host, strconv.Itoa(cfg.Server.Port)))
	if err != nil {
		return err
	}
	server := http.Server{Handler: app, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second}
	if cfg.Server.StartLog {
		log.Printf("Listening on http://%s%s", listener.Addr(), cfg.App.PublicBasePath)
	}
	result := make(chan error, 1)
	go func() { result <- server.Serve(listener) }()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			return errors.Join(err, server.Close())
		}
		return nil
	}
}
