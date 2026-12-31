package runner

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

const distRoute = "/api/agents/dist"
const maxUpdateArchive = 256 << 20
const nativePackage = "nocobase.local/server/cmd/agent-runner"

var exactVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?$`)
var checksum = regexp.MustCompile(`^[a-f0-9]{64}$`)
var ErrRestart = errors.New("runner installation updated")

type upgradeNotice struct {
	MinVersion    string `json:"minVersion"`
	LatestVersion string `json:"latestVersion"`
	DownloadURL   string `json:"downloadUrl"`
	SHA256        string `json:"sha256"`
}

type resolution struct {
	Version string `json:"version"`
	URL     string `json:"url"`
	SHA256  string `json:"sha256"`
	Size    *int64 `json:"size"`
	Product string `json:"product"`
	Kind    string `json:"kind"`
}

func runnerTarget() string {
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	return runtime.GOOS + "-" + arch
}

func (s Store) CurrentBinary() string {
	return filepath.Join(s.Home, "install", "current", "agent-runner")
}

func (s Store) Install() (string, error) {
	source, err := os.Executable()
	if err != nil {
		return "", err
	}
	f, err := os.Open(source)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return s.activate(Version, f)
}

func (s Store) Installed() bool {
	info, err := os.Stat(s.CurrentBinary())
	return err == nil && info.Mode().IsRegular()
}

func (s Store) managedExecutable() bool {
	executable, err := os.Executable()
	if err != nil {
		return false
	}
	info, err := os.Stat(executable)
	if err != nil {
		return false
	}
	current, err := os.Stat(s.CurrentBinary())
	return err == nil && os.SameFile(info, current)
}

func (s Store) installationVersion() string {
	var version string
	_ = readJSON(filepath.Join(filepath.Dir(s.CurrentBinary()), "version.json"), &version)
	return version
}

func (s Store) Update(ctx context.Context, app, server string) (string, error) {
	if !s.Installed() {
		return "", errors.New("install this native binary before updating")
	}
	targets, err := s.SelectRegistrations(app, server)
	if err != nil {
		return "", err
	}
	if len(targets) != 1 {
		return "", errors.New("select one registered application for updates")
	}
	c, err := s.connect(targets[0])
	if err != nil {
		return "", err
	}
	api, err := newAPI(c.Server, c.RunnerKey)
	if err != nil {
		return "", err
	}
	defer api.http.CloseIdleConnections()
	response, err := api.distributionGET(ctx, distRoute+"/products/"+Product+"/targets/"+runnerTarget())
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	var result struct {
		Data resolution `json:"data"`
	}
	if json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&result) != nil || result.Data.Product != Product || result.Data.Kind == "npm" {
		return "", errors.New("application did not offer a native runner archive")
	}
	return s.applyUpdate(ctx, api, upgradeNotice{LatestVersion: result.Data.Version, DownloadURL: result.Data.URL, SHA256: result.Data.SHA256}, result.Data.Size)
}

func (s Store) applyUpdate(ctx context.Context, api apiClient, notice upgradeNotice, expectedSize *int64) (string, error) {
	if len(notice.LatestVersion) > 64 || !exactVersion.MatchString(notice.LatestVersion) || !checksum.MatchString(notice.SHA256) {
		return "", errors.New("invalid runner upgrade version or checksum")
	}
	if !newerVersion(notice.LatestVersion, s.installationVersion()) {
		return "", nil
	}
	response, err := api.distributionGET(ctx, notice.DownloadURL)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if expectedSize != nil && (*expectedSize < 0 || *expectedSize > maxUpdateArchive) || response.ContentLength > maxUpdateArchive {
		return "", errors.New("runner archive exceeds download limit")
	}
	temp, err := os.CreateTemp(s.Home, ".runner-download-")
	if err != nil {
		return "", err
	}
	defer os.Remove(temp.Name())
	defer temp.Close()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(temp, hash), io.LimitReader(response.Body, maxUpdateArchive+1))
	if err != nil {
		return "", err
	}
	if n > maxUpdateArchive || expectedSize != nil && n != *expectedSize || hex.EncodeToString(hash.Sum(nil)) != notice.SHA256 {
		return "", errors.New("runner archive size or checksum mismatch")
	}
	if _, err := temp.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	binary, err := extractNative(ctx, s.Home, temp)
	if err != nil {
		return "", err
	}
	defer os.Remove(binary.Name())
	defer binary.Close()
	if _, err := s.activate(notice.LatestVersion, binary); err != nil {
		return "", err
	}
	return notice.LatestVersion, nil
}

func (c apiClient) distributionGET(ctx context.Context, address string) (*http.Response, error) {
	u, err := url.Parse(address)
	if err != nil || u.User != nil || u.Fragment != "" {
		return nil, errors.New("invalid runner distribution URL")
	}
	if u.IsAbs() {
		if u.Scheme != c.server.Scheme || !strings.EqualFold(u.Host, c.server.Host) || !strings.HasPrefix(u.Path, c.server.Path+distRoute+"/") {
			return nil, errors.New("runner distribution URL is outside its application")
		}
	} else {
		if u.Host != "" || !strings.HasPrefix(u.Path, distRoute+"/") {
			return nil, errors.New("invalid runner distribution path")
		}
		u.Scheme, u.Host = c.server.Scheme, c.server.Host
		u.Path = c.server.Path + u.Path
		if u.RawPath != "" {
			u.RawPath = c.server.EscapedPath() + u.RawPath
		}
	}
	if path.Clean(u.Path) != u.Path || strings.Contains(u.Path, "\\") {
		return nil, errors.New("invalid runner distribution path")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("x-nocobase-runner-key", c.key)
	request.Header.Set("x-nocobase-protocol", protocolVersion)
	response, err := c.http.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return nil, fmt.Errorf("runner distribution HTTP %d", response.StatusCode)
	}
	return response, nil
}

func extractNative(ctx context.Context, home string, input io.Reader) (_ *os.File, retErr error) {
	expanded, err := gzip.NewReader(input)
	if err != nil {
		return nil, err
	}
	defer expanded.Close()
	entries := tar.NewReader(io.LimitReader(expanded, maxUpdateArchive+1))
	var output *os.File
	defer func() {
		if output != nil && retErr != nil {
			output.Close()
			os.Remove(output.Name())
		}
	}()
	for i := 0; ; i++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		header, err := entries.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || i >= 10000 {
			return nil, errors.New("invalid runner archive")
		}
		name := strings.TrimPrefix(header.Name, "./")
		file := path.Base(name)
		if header.Typeflag == tar.TypeDir || (file != "agent-runner" && file != "nocobase-runner") {
			continue
		}
		if !validRelative(name) || header.Typeflag != tar.TypeReg || header.Size <= 0 || header.Size > maxUpdateArchive || output != nil {
			return nil, errors.New("runner archive has an invalid executable entry")
		}
		output, err = os.CreateTemp(home, ".runner-executable-")
		if err != nil {
			return nil, err
		}
		if _, err = io.Copy(output, entries); err != nil {
			return nil, err
		}
	}
	if output == nil {
		return nil, errors.New("runner archive contains no native runner executable")
	}
	if _, err := output.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return output, nil
}

func (s Store) activate(version string, source io.Reader) (string, error) {
	if len(version) > 64 || !exactVersion.MatchString(version) {
		return "", errors.New("invalid runner version")
	}
	install := filepath.Join(s.Home, "install")
	lock, err := takeLock(filepath.Join(install, "install.lock"))
	if err != nil {
		return "", err
	}
	defer lock.Close()
	versions := filepath.Join(install, "versions")
	if err := privateDir(versions); err != nil {
		return "", err
	}
	staging, err := os.MkdirTemp(versions, ".install-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)
	binary := filepath.Join(staging, "agent-runner")
	file, err := os.OpenFile(binary, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		return "", err
	}
	_, copyErr := io.Copy(file, source)
	if err := errors.Join(copyErr, file.Close()); err != nil {
		return "", err
	}
	metadata, err := buildinfo.ReadFile(binary)
	if err != nil || metadata.Path != nativePackage {
		return "", errors.New("archive executable is not the native Go agent runner")
	}
	for _, setting := range metadata.Settings {
		if setting.Key == "GOOS" && setting.Value != runtime.GOOS || setting.Key == "GOARCH" && setting.Value != runtime.GOARCH {
			return "", errors.New("runner binary targets a different platform")
		}
	}
	if err := writeJSON(filepath.Join(staging, "version.json"), version); err != nil {
		return "", err
	}
	// Use a unique release directory so installing a source rebuild can replace the same version atomically.
	release := version + "-" + strings.TrimPrefix(filepath.Base(staging), ".install-")
	if err := os.Rename(staging, filepath.Join(versions, release)); err != nil {
		return "", err
	}
	next := filepath.Join(install, ".current-"+release)
	if err := os.Symlink(filepath.Join("versions", release), next); err != nil {
		return "", err
	}
	defer os.Remove(next)
	if err := os.Rename(next, filepath.Dir(s.CurrentBinary())); err != nil {
		return "", err
	}
	return s.CurrentBinary(), nil
}

func newerVersion(next, current string) bool {
	a, b := exactVersion.FindStringSubmatch(next), exactVersion.FindStringSubmatch(current)
	if a == nil {
		return false
	}
	if b == nil {
		return true
	}
	compareNumber := func(a, b string) int {
		if len(a) != len(b) {
			return len(a) - len(b)
		}
		return strings.Compare(a, b)
	}
	for i := 1; i <= 3; i++ {
		if cmp := compareNumber(a[i], b[i]); cmp != 0 {
			return cmp > 0
		}
	}
	if a[4] == b[4] || b[4] == "" {
		return false
	}
	if a[4] == "" {
		return true
	}
	left, right := strings.Split(a[4], "."), strings.Split(b[4], ".")
	for i := range min(len(left), len(right)) {
		x, y := left[i], right[i]
		if x == y {
			continue
		}
		_, xe := strconv.ParseUint(x, 10, 64)
		_, ye := strconv.ParseUint(y, 10, 64)
		switch {
		case xe == nil && ye == nil:
			return compareNumber(x, y) > 0
		case xe == nil:
			return false
		case ye == nil:
			return true
		default:
			return x > y
		}
	}
	return len(left) > len(right)
}
