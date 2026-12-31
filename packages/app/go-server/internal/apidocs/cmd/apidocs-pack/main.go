// Command apidocs-pack copies the stock app-server's Swagger UI and OpenAPI
// CLI export into a Go server distribution.
package main

import (
	"flag"
	"fmt"
	"os"

	"nocobase.local/server/internal/apidocs"
)

func main() {
	stockDist := flag.String("stock-dist", "", "stock app-server dist directory containing swagger-ui/")
	openapi := flag.String("openapi", "", "JSON file from the stock nocobase openapi export command")
	out := flag.String("out", "", "destination directory for openapi.json and swagger-ui/")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: apidocs-pack -stock-dist DIR -openapi FILE -out DIR")
		flag.PrintDefaults()
	}
	flag.Parse()
	if *stockDist == "" || *openapi == "" || *out == "" || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := apidocs.PackageDistribution(*stockDist, *openapi, *out); err != nil {
		fmt.Fprintf(os.Stderr, "apidocs-pack: %v\n", err)
		os.Exit(1)
	}
}
