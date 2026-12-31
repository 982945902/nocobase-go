package main

import (
	"context"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"nocobase.local/server/internal/cliclient"
)

// Release builds can set these values using linker flags.
var version string
var product = "nocobase-app"
var sourceBin = "nocobase-app"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	bin := filepath.Base(os.Args[0])
	if runtime.GOOS == "windows" {
		bin = strings.TrimSuffix(bin, ".exe")
	}
	if bin == "nocobase" || bin == "" {
		bin = "nocobase-app"
	}
	os.Exit(cliclient.Run(ctx, os.Args[1:], cliclient.Options{Bin: bin, Version: version, Product: product, SourceBin: sourceBin}))
}
