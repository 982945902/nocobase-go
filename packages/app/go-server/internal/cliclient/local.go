package cliclient

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

type localFlags map[string][]string

func (f localFlags) get(name string) string {
	values := f[name]
	if len(values) == 0 {
		return ""
	}
	return values[len(values)-1]
}

func parseLocal(args []string, values, switches string) (localFlags, []string, *failure) {
	flags := make(localFlags)
	var words []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			words = append(words, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") {
			words = append(words, arg)
			continue
		}
		name, value, inline := strings.Cut(arg, "=")
		if !strings.HasPrefix(name, "--") {
			return nil, nil, usage("Unknown option %s.", name)
		}
		name = strings.TrimPrefix(name, "--")
		switch {
		case strings.Contains(" "+values+" ", " "+name+" ") && name != "":
			if !inline && i+1 < len(args) && !strings.HasPrefix(args[i+1], "--") {
				i++
				value = args[i]
			}
			if value == "" {
				return nil, nil, usage("--%s needs a value.", name)
			}
		case strings.Contains(" "+switches+" ", " "+name+" ") && name != "" && !inline:
			value = "true"
		default:
			return nil, nil, usage("Unknown option --%s.", name)
		}
		flags[name] = append(flags[name], value)
	}
	return flags, words, nil
}

func (c *client) userHome() string {
	if c.UserHome != "" {
		return c.localPath(c.UserHome)
	}
	home, _ := os.UserHomeDir()
	return home
}

func (c *client) expandedPath(name string) string {
	if name == "~" {
		return c.userHome()
	}
	if strings.HasPrefix(name, "~/") {
		return filepath.Join(c.userHome(), name[2:])
	}
	return c.localPath(name)
}

func (c *client) executable() (string, error) {
	if c.Executable != "" {
		return c.localPath(c.Executable), nil
	}
	return os.Executable()
}

func (c *client) packageRoot() string {
	if c.PackageRoot != "" {
		return c.localPath(c.PackageRoot)
	}
	file, err := c.executable()
	if err != nil {
		return ""
	}
	file, err = filepath.EvalSymlinks(file)
	if err != nil {
		return ""
	}
	dir := filepath.Dir(file)
	if filepath.Base(dir) == "bin" {
		return filepath.Dir(dir)
	}
	return dir
}

func safeArchivePath(name string) bool {
	return name != "" && !strings.HasPrefix(name, "/") && !strings.ContainsAny(name, "\\:\x00") && !strings.Contains("/"+name+"/", "/../") && filepath.IsLocal(filepath.FromSlash(path.Clean(name)))
}

// Archives are streamed and links are rejected even when nothing is extracted.
func readLocalArchive(input io.Reader, limit int64, visit func(*tar.Header, io.Reader) error) error {
	buffered := bufio.NewReader(input)
	var stream io.Reader = buffered
	if magic, err := buffered.Peek(2); err == nil && magic[0] == 0x1f && magic[1] == 0x8b {
		expanded, err := gzip.NewReader(buffered)
		if err != nil {
			return err
		}
		defer expanded.Close()
		stream = expanded
	}
	bounded := &io.LimitedReader{R: stream, N: limit + 1}
	reader := tar.NewReader(bounded)
	for count := 0; ; count++ {
		h, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if count >= 100000 || !safeArchivePath(h.Name) || len(h.Name) > 240 || (h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeDir) || h.Size < 0 || h.Size > bounded.N {
			return fmt.Errorf("invalid archive entry %q", h.Name)
		}
		if err := visit(h, reader); err != nil {
			return err
		}
	}
	// Finish the compressed stream to check its checksum and detect excess data.
	if _, err := io.Copy(io.Discard, bounded); err != nil {
		return err
	}
	if bounded.N == 0 {
		return errors.New("expanded archive exceeds its size limit")
	}
	return nil
}

func (c *client) localResult(id string, data any, text string) int {
	return c.showResult(commandName(id), map[string]any{"data": data}, text, false)
}
