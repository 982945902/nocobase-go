package installer

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"debug/elf"
	"debug/macho"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

const binary = "dist/nocobase"

// BuildTarget uses the upstream deployment manifest's platform and architecture spellings.
type BuildTarget struct {
	Platform  string `json:"platform"`
	Arch      string `json:"arch"`
	Libc      string `json:"libc,omitempty"`
	NodeMajor int    `json:"nodeMajor,omitempty"`
}

type Manifest struct {
	Name     string   `json:"name"`
	Version  string   `json:"version"`
	NocoBase Metadata `json:"nocobase"`
}

type Metadata struct {
	BuildTarget BuildTarget `json:"buildTarget"`
	BuiltAt     string      `json:"builtAt"`
	BasePath    string      `json:"basePath,omitempty"`
	Relocatable bool        `json:"relocatable,omitempty"`
	Runtime     string      `json:"runtime,omitempty"`
}

var versionPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-([0-9A-Za-z-]+\.)*[0-9A-Za-z-]+)?(\+([0-9A-Za-z-]+\.)*[0-9A-Za-z-]+)?$`)

func compareVersion(a, b string) int {
	a, _, _ = strings.Cut(a, "+")
	b, _, _ = strings.Cut(b, "+")
	av, ap, _ := strings.Cut(a, "-")
	bv, bp, _ := strings.Cut(b, "-")
	compare := func(a, b string) int {
		if a == b {
			return 0
		}
		if isDigits(a) && isDigits(b) && len(a) != len(b) {
			return len(a) - len(b)
		}
		return strings.Compare(a, b)
	}
	for i, v := range strings.Split(av, ".") {
		if diff := compare(v, strings.Split(bv, ".")[i]); diff != 0 {
			return diff
		}
	}
	if ap == "" || bp == "" {
		return strings.Compare(bp, ap)
	}
	left, right := strings.Split(ap, "."), strings.Split(bp, ".")
	for i, v := range left {
		if i == len(right) {
			return 1
		}
		w := right[i]
		if isDigits(v) != isDigits(w) {
			if isDigits(v) {
				return -1
			}
			return 1
		}
		if diff := compare(v, w); diff != 0 {
			return diff
		}
	}
	return len(left) - len(right)
}

func isDigits(text string) bool { return text != "" && strings.Trim(text, "0123456789") == "" }

func archName(arch string) string {
	switch arch {
	case "amd64":
		return "x64"
	case "386":
		return "ia32"
	default:
		return arch
	}
}

func readManifest(dir string) (Manifest, string, error) {
	var m Manifest
	if err := readJSON(filepath.Join(dir, "dist", "package.json"), &m); err != nil {
		return m, "", fail("ARCHIVE_INVALID", 2, err)
	}
	date, err := time.Parse(time.RFC3339Nano, m.NocoBase.BuiltAt)
	if err != nil || !versionPattern.MatchString(m.Version) || strings.TrimSpace(m.Name) == "" || (!m.NocoBase.Relocatable && m.NocoBase.BasePath == "") {
		return m, "", fail("ARCHIVE_INVALID", 2, errors.New("dist/package.json must name the app, semantic version, build time and mount policy"))
	}
	return m, m.Version + "_" + date.UTC().Format("20060102T150405Z"), nil
}

func checkBinary(file string, target BuildTarget) error {
	if target.Platform != runtime.GOOS || archName(target.Arch) != archName(runtime.GOARCH) || target.NodeMajor != 0 || target.Libc != "" {
		return fail("BUILD_TARGET_MISMATCH", 2, fmt.Errorf("build targets %s/%s (libc %q, Node %d); expected portable Go %s/%s", target.Platform, target.Arch, target.Libc, target.NodeMajor, runtime.GOOS, archName(runtime.GOARCH)))
	}
	info, err := os.Lstat(file)
	if err != nil {
		return fail("ARCHIVE_INVALID", 2, err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return fail("ARCHIVE_INVALID", 2, fmt.Errorf("%s must be a regular executable", binary))
	}
	actual, err := detectBinary(file)
	if err != nil {
		return fail("ARCHIVE_INVALID", 2, err)
	}
	if actual.Platform != target.Platform || archName(actual.Arch) != archName(target.Arch) {
		return failure("BUILD_TARGET_MISMATCH", 2, "executable targets %s/%s but the manifest declares %s/%s", actual.Platform, actual.Arch, target.Platform, target.Arch)
	}
	return nil
}

func detectBinary(file string) (BuildTarget, error) {
	if image, err := elf.Open(file); err == nil {
		defer image.Close()
		var arch string
		switch image.Machine {
		case elf.EM_X86_64:
			arch = "x64"
		case elf.EM_386:
			arch = "ia32"
		case elf.EM_AARCH64:
			arch = "arm64"
		case elf.EM_ARM:
			arch = "arm"
		case elf.EM_RISCV:
			if image.Class == elf.ELFCLASS64 {
				arch = "riscv64"
			}
		case elf.EM_PPC64:
			if image.Data == elf.ELFDATA2LSB {
				arch = "ppc64le"
			} else {
				arch = "ppc64"
			}
		case elf.EM_S390:
			arch = "s390x"
		}
		if arch != "" && (image.Type == elf.ET_EXEC || image.Type == elf.ET_DYN) {
			return BuildTarget{Platform: "linux", Arch: arch}, nil
		}
	}
	if image, err := macho.Open(file); err == nil {
		defer image.Close()
		if image.Type == macho.TypeExec {
			switch image.Cpu {
			case macho.CpuAmd64:
				return BuildTarget{Platform: "darwin", Arch: "x64"}, nil
			case macho.CpuArm64:
				return BuildTarget{Platform: "darwin", Arch: "arm64"}, nil
			}
		}
	}
	return BuildTarget{}, errors.New("expected an executable Linux ELF or macOS Mach-O binary")
}

func extract(ctx context.Context, archive io.Reader, dest string, npm bool) error {
	buffered := bufio.NewReader(archive)
	signature, _ := buffered.Peek(2)
	if len(signature) == 2 && signature[0] == 0x1f && signature[1] == 0x8b {
		uncompressed, err := gzip.NewReader(buffered)
		if err != nil {
			return err
		}
		defer uncompressed.Close()
		archive = uncompressed
	} else {
		archive = buffered
	}
	r := tar.NewReader(archive)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		h, err := r.Next()
		if err == io.EOF {
			_, err = io.Copy(io.Discard, contextReader{ctx, archive})
			return err
		}
		if err != nil {
			return err
		}
		name := strings.TrimSuffix(strings.TrimPrefix(h.Name, "./"), "/")
		if npm {
			if name == "package" && h.Typeflag == tar.TypeDir {
				continue
			}
			if !strings.HasPrefix(name, "package/") {
				return fmt.Errorf("invalid npm archive path %q", h.Name)
			}
			name = strings.TrimPrefix(name, "package/")
		}
		if (name == "." || name == "") && h.Typeflag == tar.TypeDir {
			continue
		}
		if !fs.ValidPath(name) || strings.Contains(name, `\`) || path.IsAbs(name) {
			return fmt.Errorf("invalid archive path %q", h.Name)
		}
		target := filepath.Join(dest, filepath.FromSlash(name))
		switch h.Typeflag {
		case tar.TypeDir:
			if err = os.MkdirAll(target, 0755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err = os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return err
			}
			mode := fs.FileMode(0644) | fs.FileMode(h.Mode)&0111
			file, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
			if err != nil {
				return err
			}
			_, err = io.Copy(file, contextReader{ctx, r})
			if err = errors.Join(err, file.Close()); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported archive entry %q (type %q)", h.Name, h.Typeflag)
		}
	}
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

// Pack creates a portable Go deployment archive from a staged deployment root.
// Its package manifest is updated inside the archive without editing the source root.
func Pack(ctx context.Context, root, output, version string, builtAt time.Time) error {
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	out, err := filepath.Abs(output)
	if err != nil {
		return err
	}
	dist := filepath.Join(root, "dist")
	if rel, e := filepath.Rel(dist, out); e == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))) {
		return errors.New("archive output must be outside dist")
	}
	target, err := detectBinary(filepath.Join(root, binary))
	if err != nil {
		return err
	}
	var pkg map[string]json.RawMessage
	if err = readJSON(filepath.Join(root, "dist/package.json"), &pkg); err != nil {
		return err
	}
	var name string
	if err = json.Unmarshal(pkg["name"], &name); err != nil || name == "" {
		return errors.New("dist/package.json requires an app name")
	}
	if version == "" {
		_ = json.Unmarshal(pkg["version"], &version)
	}
	if !versionPattern.MatchString(version) {
		return fmt.Errorf("invalid semantic version %q", version)
	}
	pkg["version"], _ = json.Marshal(version)
	var metadata map[string]json.RawMessage
	if raw := pkg["nocobase"]; len(raw) > 0 && json.Unmarshal(raw, &metadata) != nil {
		return errors.New("invalid nocobase metadata in dist/package.json")
	}
	if metadata == nil {
		metadata = make(map[string]json.RawMessage)
	}
	metadata["buildTarget"], _ = json.Marshal(target)
	metadata["builtAt"], _ = json.Marshal(builtAt.UTC().Format(time.RFC3339Nano))
	metadata["runtime"] = json.RawMessage(`"go"`)
	metadata["relocatable"] = json.RawMessage(`true`)
	delete(metadata, "basePath")
	pkg["nocobase"], _ = json.Marshal(metadata)
	manifest, err := json.MarshalIndent(pkg, "", "  ")
	if err != nil {
		return err
	}
	return createTar(out, func(w *tar.Writer) error {
		if info, err := os.Stat(filepath.Join(root, "config.example.yml")); err == nil && info.Mode().IsRegular() {
			if err = tarFile(ctx, w, filepath.Join(root, "config.example.yml"), "config.example.yml", nil); err != nil {
				return err
			}
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return filepath.WalkDir(filepath.Join(root, "dist"), func(file string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				return ctx.Err()
			}
			name, err := filepath.Rel(root, file)
			if err != nil {
				return err
			}
			var replacement []byte
			if name == "dist/package.json" {
				replacement = manifest
			}
			return tarFile(ctx, w, file, filepath.ToSlash(name), replacement)
		})
	})
}

func createTar(output string, write func(*tar.Writer) error) error {
	if err := os.MkdirAll(filepath.Dir(output), 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(output), ".archive-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	gz := gzip.NewWriter(f)
	w := tar.NewWriter(gz)
	err = errors.Join(write(w), w.Close(), gz.Close(), f.Sync(), f.Close())
	if err != nil {
		return err
	}
	return os.Link(f.Name(), output)
}

func tarFile(ctx context.Context, w *tar.Writer, file, name string, replacement []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := os.Lstat(file)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("cannot archive nonregular file %s", name)
	}
	h, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return err
	}
	h.Name = name
	if name == binary || name == "installer/app-installer" {
		h.Mode |= 0111
	}
	if replacement != nil {
		h.Size = int64(len(replacement))
	}
	if err = w.WriteHeader(h); err != nil {
		return err
	}
	if replacement != nil {
		_, err = w.Write(replacement)
		return err
	}
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, contextReader{ctx, f})
	return err
}
