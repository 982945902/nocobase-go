package apidocs

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const (
	DocumentFilename   = "openapi.json"
	SwaggerUIDirectory = "swagger-ui"
)

// Files with a media type may be served by the docs router. The other files
// travel with their upstream assets solely for distribution and licensing.
var swaggerUIAssets = map[string]string{
	"swagger-ui-bundle.js":             "text/javascript; charset=utf-8",
	"swagger-ui.css":                   "text/css; charset=utf-8",
	"favicon-32x32.png":                "image/png",
	"favicon-16x16.png":                "image/png",
	"swagger-ui-bundle.js.LICENSE.txt": "",
	"LICENSE":                         "",
	"NOTICE":                          "",
}

// PackageDistribution stages the stock CLI's OpenAPI export and the Swagger
// UI files shipped by app-server's build, then installs them in outputDir.
func PackageDistribution(stockDistDir, documentPath, outputDir string) error {
	body, err := os.ReadFile(documentPath)
	if err != nil {
		return err
	}
	if _, _, err := parseDocument(body); err != nil {
		return err
	}
	stockAssets, err := os.OpenRoot(filepath.Join(stockDistDir, SwaggerUIDirectory))
	if err != nil {
		return err
	}
	defer stockAssets.Close()

	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return err
	}
	stagingDir, err := os.MkdirTemp(outputDir, ".apidocs-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stagingDir)
	if err := os.WriteFile(filepath.Join(stagingDir, DocumentFilename), body, 0o644); err != nil {
		return err
	}
	stagingAssets := filepath.Join(stagingDir, SwaggerUIDirectory)
	if err := os.Mkdir(stagingAssets, 0o755); err != nil {
		return err
	}
	for name := range swaggerUIAssets {
		if err := copyAsset(stockAssets, name, filepath.Join(stagingAssets, name)); err != nil {
			return fmt.Errorf("package Swagger UI asset %s: %w", name, err)
		}
	}

	outputAssets := filepath.Join(outputDir, SwaggerUIDirectory)
	if err := os.MkdirAll(outputAssets, 0o755); err != nil {
		return err
	}
	for name := range swaggerUIAssets {
		if err := os.Rename(filepath.Join(stagingAssets, name), filepath.Join(outputAssets, name)); err != nil {
			return err
		}
	}
	return os.Rename(filepath.Join(stagingDir, DocumentFilename), filepath.Join(outputDir, DocumentFilename))
}

func copyAsset(source *os.Root, name, destination string) error {
	input, err := source.Open(name)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.Create(destination)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(output, input)
	closeErr := output.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}
