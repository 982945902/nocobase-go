package installer

import (
	"crypto/sha512"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestInstallerPublishedArchiveIntegrity(t *testing.T) {
	const contents = "published release archive"
	digest := sha512.Sum512([]byte(contents))
	integrity := "sha512-" + base64.StdEncoding.EncodeToString(digest[:])
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/@nocobase/sample":
			fmt.Fprintf(w, `{"dist-tags":{"beta":"1.0.0"},"versions":{"1.0.0":{"name":"@nocobase/sample","version":"1.0.0","dist":{"tarball":"http://%s/good","integrity":"%s"}},"2.0.0":{"name":"@nocobase/sample","version":"2.0.0","dist":{"tarball":"http://%s/bad","integrity":"%s"}}}}`, r.Host, integrity, r.Host, integrity)
		case "/good":
			fmt.Fprint(w, contents)
		case "/bad":
			fmt.Fprint(w, "changed archive")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	file, ref, err := downloadApp(t.Context(), "sample@beta", server.URL, t.TempDir())
	if err != nil || ref != "@nocobase/sample@1.0.0" {
		t.Fatalf("reference %s: %v", ref, err)
	}
	bytes, err := os.ReadFile(file)
	if err != nil || string(bytes) != contents {
		t.Fatalf("archive = %q: %v", bytes, err)
	}
	if _, _, err = downloadApp(t.Context(), "@nocobase/sample@2.0.0", server.URL, t.TempDir()); err == nil {
		t.Fatal("accepted changed archive")
	}
}
