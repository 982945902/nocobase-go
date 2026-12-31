package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"

	"nocobase.local/server/internal/inventory"
)

func main() {
	root := flag.String("root", "", "NocoBase checkout root (defaults to searching upward from the working directory)")
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "Write the static v3 TypeScript reference manifest to standard output.")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}

	if *root == "" {
		detected, err := inventory.FindRoot(".")
		if err != nil {
			fail(err)
		}
		*root = detected
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := inventory.Generate(ctx, *root, os.Stdout)
	stop()
	if err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
