package installer

import (
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const defaultRegistry = "https://registry.npmjs.org"

var packageRef = regexp.MustCompile(`^((?:@[a-z0-9][a-z0-9._-]*/)?[a-z0-9][a-z0-9._-]*)(?:@([a-zA-Z0-9][a-zA-Z0-9.+_-]*))?$`)

func registryURL(raw string) string {
	if raw == "" {
		raw = os.Getenv("NOCOBASE_REGISTRY")
	}
	if raw == "" {
		raw = defaultRegistry
	}
	return strings.TrimRight(raw, "/")
}

type packageVersion struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Dist    struct {
		Tarball   string `json:"tarball"`
		Integrity string `json:"integrity"`
	} `json:"dist"`
}

func downloadApp(ctx context.Context, spec, registry, stage string) (string, string, error) {
	matches := packageRef.FindStringSubmatch(spec)
	if matches == nil {
		return "", "", failure("INVALID_USAGE", 2, "invalid npm package reference %q", spec)
	}
	name, selector := matches[1], matches[2]
	if !strings.HasPrefix(name, "@") {
		name = "@nocobase/" + name
	}
	if selector == "" {
		selector = "latest"
	}
	registry = registryURL(registry)
	u, err := url.Parse(registry)
	if err != nil || !webURL(u) || u.RawQuery != "" || u.Fragment != "" {
		return "", "", failure("INVALID_USAGE", 2, "invalid package registry")
	}
	client := &http.Client{Timeout: 5 * time.Minute}
	request := func(raw string) (*http.Response, error) {
		req, e := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
		if e != nil {
			return nil, e
		}
		if token := os.Getenv("NODE_AUTH_TOKEN"); token != "" && req.URL.Scheme == "https" && req.URL.Host == u.Host {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		response, e := client.Do(req)
		if e != nil {
			return nil, e
		}
		if response.StatusCode != http.StatusOK {
			response.Body.Close()
			return nil, fmt.Errorf("registry returned %s", response.Status)
		}
		return response, nil
	}
	response, err := request(registry + "/" + url.PathEscape(name))
	if err != nil {
		return "", "", fail("REGISTRY_FAILED", 1, err)
	}
	var manifest struct {
		Tags     map[string]string         `json:"dist-tags"`
		Versions map[string]packageVersion `json:"versions"`
	}
	err = json.NewDecoder(io.LimitReader(response.Body, 32<<20)).Decode(&manifest)
	response.Body.Close()
	if err != nil {
		return "", "", fail("REGISTRY_FAILED", 1, err)
	}
	version := selector
	if tag := manifest.Tags[selector]; tag != "" {
		version = tag
	}
	pkg, ok := manifest.Versions[version]
	if !ok || pkg.Name != name || pkg.Version != version || !versionPattern.MatchString(version) {
		return "", "", failure("PACKAGE_VERSION_NOT_FOUND", 2, "no valid registry release for %s@%s", name, selector)
	}
	archiveURL, err := url.Parse(pkg.Dist.Tarball)
	if err != nil || !webURL(archiveURL) {
		return "", "", failure("REGISTRY_FAILED", 1, "package has an invalid tarball URL")
	}
	check, expected := parseIntegrity(pkg.Dist.Integrity)
	if check == nil {
		return "", "", failure("REGISTRY_FAILED", 1, "package has no valid SHA-256 or SHA-512 integrity metadata")
	}
	response, err = request(archiveURL.String())
	if err != nil {
		return "", "", fail("REGISTRY_FAILED", 1, err)
	}
	defer response.Body.Close()
	file := filepath.Join(stage, "download.tgz")
	out, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", "", err
	}
	_, err = io.Copy(io.MultiWriter(out, check), response.Body)
	closeErr := out.Close()
	if err != nil {
		return "", "", err
	}
	if closeErr != nil {
		return "", "", closeErr
	}
	if actual := base64.StdEncoding.EncodeToString(check.Sum(nil)); actual != expected {
		return "", "", failure("ARCHIVE_INTEGRITY", 2, "downloaded package failed integrity verification")
	}
	return file, name + "@" + version, nil
}
func webURL(u *url.URL) bool {
	return u != nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" && u.User == nil
}
func parseIntegrity(raw string) (hash.Hash, string) {
	fields := strings.Fields(raw)
	for _, algorithm := range []string{"sha512", "sha256"} {
		for _, field := range fields {
			name, encoded, _ := strings.Cut(field, "-")
			if name != algorithm {
				continue
			}
			digest, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				continue
			}
			switch {
			case algorithm == "sha512" && len(digest) == sha512.Size:
				return sha512.New(), encoded
			case algorithm == "sha256" && len(digest) == sha256.Size:
				return sha256.New(), encoded
			}
		}
	}
	return nil, ""
}
func releaseDigest(ctx context.Context, root string) ([]byte, error) {
	sum := sha256.New()
	err := filepath.WalkDir(root, func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return ctx.Err()
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("unexpected nonregular release file %s", file)
		}
		name, err := filepath.Rel(root, file)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if _, err = fmt.Fprintf(sum, "%s\x00%d\x00%d\x00", filepath.ToSlash(name), info.Size(), info.Mode().Perm()&0111); err != nil {
			return err
		}
		f, err := os.Open(file)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(sum, contextReader{ctx, f})
		return err
	})
	if err != nil {
		return nil, err
	}
	return sum.Sum(nil), nil
}
