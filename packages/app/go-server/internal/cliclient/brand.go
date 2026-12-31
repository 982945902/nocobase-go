package cliclient

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

var cliEnvPrefix = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

type cliBrand struct {
	Bin                string `json:"bin"`
	DisplayName        string `json:"displayName"`
	EnvPrefix          string `json:"envPrefix"`
	Product            string `json:"product"`
	StateDir           string `json:"stateDir"`
	RunCredentialsFile string `json:"runCredentialsFile"`
	KeychainService    string `json:"keychainService"`
	HomeEnv            string `json:"homeEnv"`
	KeychainEnv        string `json:"keychainEnv"`
}

func (c *client) loadCLIInstalledBrand() {
	root := c.packageRoot()
	if filepath.Base(filepath.Dir(root)) != "versions" || !cliVersionPattern.MatchString(filepath.Base(root)) {
		return
	}
	file := filepath.Join(filepath.Dir(filepath.Dir(root)), "brand.json")
	if safeLocalType(file, false) != nil {
		return
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return
	}
	var brand cliBrand
	if json.Unmarshal(raw, &brand) != nil || !cliBrandName.MatchString(brand.Bin) {
		return
	}
	c.Bin = brand.Bin
	for _, item := range []struct {
		field *string
		value string
	}{
		{&c.DisplayName, brand.DisplayName}, {&c.StateDir, brand.StateDir}, {&c.RunCredentialsFile, brand.RunCredentialsFile},
		{&c.KeychainService, brand.KeychainService}, {&c.HomeEnv, brand.HomeEnv}, {&c.KeychainEnv, brand.KeychainEnv},
	} {
		if item.value != "" {
			*item.field = item.value
		}
	}
	if cliEnvPrefix.MatchString(brand.EnvPrefix) {
		c.EnvPrefix = brand.EnvPrefix
	}
	if cliBrandName.MatchString(brand.Product) {
		c.Product = brand.Product
	}
}

func (c *client) servedCLIBrand(s *session, product string) *cliBrand {
	value, f := c.sessionRequest(s, http.MethodGet, serverPath(s.server, "/api/agents/cli/info"), nil, true)
	if f != nil {
		return nil
	}
	var brand cliBrand
	if decodeCLIData(value, &brand) != nil || !cliBrandName.MatchString(brand.Bin) {
		return nil
	}
	brand.DisplayName = strings.TrimSpace(brand.DisplayName)
	if brand.DisplayName == "" {
		brand.DisplayName = c.DisplayName
	}
	if !cliEnvPrefix.MatchString(brand.EnvPrefix) {
		brand.EnvPrefix = c.EnvPrefix
	}
	if brand.Bin == c.Bin && brand.DisplayName == c.DisplayName && brand.EnvPrefix == c.EnvPrefix {
		return nil
	}
	brand.Product, brand.StateDir, brand.RunCredentialsFile = product, c.StateDir, c.RunCredentialsFile
	brand.KeychainService, brand.HomeEnv, brand.KeychainEnv = c.KeychainService, c.HomeEnv, c.KeychainEnv
	return &brand
}

func cliExecutableName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

func (i cliInstallation) commandLink(name string) (string, string, error) {
	if i.binLink == "" {
		return "", "", nil
	}
	if !filepath.IsAbs(i.binLink) {
		return "", "", errors.New("invalid installed CLI command link")
	}
	link := filepath.Join(filepath.Dir(i.binLink), cliExecutableName(name))
	target := filepath.Join(i.current, "bin", cliExecutableName(name))
	current, err := os.Readlink(link)
	if errors.Is(err, os.ErrNotExist) || (err == nil && current == target) {
		return link, target, nil
	}
	return "", "", fmt.Errorf("the command %s is already in use at %s", name, link)
}

func linkCLIAlias(directory, source, alias string) error {
	if source == alias {
		return nil
	}
	dir := filepath.Join(directory, "bin")
	original := filepath.Join(dir, cliExecutableName(source))
	target := filepath.Join(dir, cliExecutableName(alias))
	if err := os.Link(original, target); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		actual, err := os.Lstat(target)
		if err != nil {
			return err
		}
		expected, err := os.Stat(original)
		if err == nil && os.SameFile(actual, expected) {
			return nil
		}
		return fmt.Errorf("the CLI package already has a different %s command", alias)
	}
	return nil
}

func preserveCLIAliases(install cliInstallation, staged, command string) error {
	oldBin := filepath.Join(install.prefix, "versions", install.version, "bin")
	original, err := os.Lstat(filepath.Join(oldBin, cliExecutableName(command)))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !original.Mode().IsRegular() {
		return errors.New("the installed CLI executable is not a regular file")
	}
	entries, err := os.ReadDir(oldBin)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if runtime.GOOS == "windows" {
			var ok bool
			name, ok = strings.CutSuffix(name, ".exe")
			if !ok {
				continue
			}
		}
		if name == command || !cliBrandName.MatchString(name) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if os.SameFile(info, original) {
			if err := linkCLIAlias(staged, command, name); err != nil {
				return err
			}
		}
	}
	return nil
}

func (i cliInstallation) writeBrand(root, source string, brand *cliBrand) error {
	link, target, err := i.commandLink(brand.Bin)
	if err != nil {
		return err
	}
	if err := linkCLIAlias(root, source, brand.Bin); err != nil {
		return err
	}
	created := false
	if link != "" {
		if err := os.Symlink(target, link); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		} else if err == nil {
			created = true
		} else if _, _, err := i.commandLink(brand.Bin); err != nil {
			return err
		}
	}
	if err := writeAtomic(filepath.Join(i.prefix, "brand.json"), brand); err != nil {
		if created {
			err = errors.Join(err, os.Remove(link))
		}
		return err
	}
	return nil
}
