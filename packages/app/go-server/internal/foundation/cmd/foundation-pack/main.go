// Command foundation-pack stages the default application's Foundation catalog.
package main

import (
	"flag"
	"fmt"
	"os"

	"nocobase.local/server/internal/foundation"
)

func main() {
	workspace := flag.String("workspace", "", "path to the NocoBase workspace root")
	out := flag.String("out", "", "distribution directory containing the built package.json")
	flag.Parse()
	if *workspace == "" || *out == "" || flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "Usage: foundation-pack -workspace DIR -out DIR")
		os.Exit(2)
	}
	if err := foundation.PackageDistribution(*workspace, *out); err != nil {
		fmt.Fprintf(os.Stderr, "foundation-pack: %v\n", err)
		os.Exit(1)
	}
}
