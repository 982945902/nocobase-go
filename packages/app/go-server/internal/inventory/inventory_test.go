package inventory

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestReferenceManifest(t *testing.T) {
	if testing.Short() {
		t.Skip("reference manifest replay runs the workspace TypeScript compiler")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("reference manifest replay requires Node.js")
	}
	root, err := FindRoot(".")
	if err != nil {
		t.Skipf("reference manifest replay requires the NocoBase checkout: %v", err)
	}
	probe := exec.CommandContext(t.Context(), "node", "-e", `try { require.resolve('typescript6'); require.resolve('hono'); } catch (error) { if (error.code === 'MODULE_NOT_FOUND') process.exit(2); throw error; }`)
	probe.Dir = root
	if output, err := probe.CombinedOutput(); err != nil {
		if status, ok := err.(*exec.ExitError); ok && status.ExitCode() == 2 {
			t.Skip("reference manifest replay requires installed workspace dependencies")
		}
		t.Fatalf("checking workspace dependencies: %v\n%s", err, output)
	}

	fixture := filepath.Join("testdata", "v3-reference-v1.json")
	want, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	if err := Generate(t.Context(), root, &got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(want, got.Bytes()) {
		t.Fatalf("%s differs from the checkout. From packages/app/go-server, regenerate it with go run ./internal/inventory/cmd > internal/inventory/%s", fixture, fixture)
	}
}
