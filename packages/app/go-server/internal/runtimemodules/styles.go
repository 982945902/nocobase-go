package runtimemodules

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moejs"
	"github.com/evanw/esbuild/pkg/api"
)

// Only the installed Tailwind compiler and this wrapper execute in MoeJS.
// Project source reaches Tailwind exclusively as utility candidate strings.
const tailwindWrapper = `
import { compile } from './dist/lib.mjs';
export async function generate(candidates) {
  const compiler = await compile('@reference "runtime-theme";\n@tailwind utilities;', {
    base: '',
    loadStylesheet(id, base) { return loadStyle(id, base); },
    loadModule() { throw Error('Runtime themes cannot load executable plugins or configuration'); },
  });
  return compiler.build(candidates);
}
`

type tailwindCompiler struct {
	directory   string
	fingerprint func() (string, error)
	load        func() (*moejs.Module, error)
}

func newTailwindCompiler(directory string) *tailwindCompiler {
	t := &tailwindCompiler{directory: directory}
	t.fingerprint = sync.OnceValues(func() (string, error) {
		if directory == "" {
			return "", fmt.Errorf("runtime module CSS requires the installed Tailwind CSS package")
		}
		data, err := os.ReadFile(filepath.Join(directory, "package.json"))
		if err != nil {
			return "", fmt.Errorf("read Tailwind CSS package metadata: %w", err)
		}
		var pkg struct{ Name, Version string }
		if err := json.Unmarshal(data, &pkg); err != nil || pkg.Name != "tailwindcss" || pkg.Version == "" {
			return "", fmt.Errorf("invalid Tailwind CSS package at %q", directory)
		}
		return pkg.Version, nil
	})
	t.load = sync.OnceValues(func() (*moejs.Module, error) {
		directory, err := filepath.Abs(directory)
		if err != nil {
			return nil, err
		}
		result := api.Build(api.BuildOptions{
			AbsWorkingDir: directory, Stdin: &api.StdinOptions{Contents: tailwindWrapper, Loader: api.LoaderJS, ResolveDir: directory, Sourcefile: "runtime-tailwind.js"},
			Format: api.FormatESModule, Platform: api.PlatformNeutral, Bundle: true, Target: api.ES2022,
			TsconfigRaw: `{}`, LogLevel: api.LogLevelSilent, LegalComments: api.LegalCommentsNone,
		})
		if len(result.Errors) != 0 {
			return nil, fmt.Errorf("load Tailwind CSS compiler: %w", compileErrors(result.Errors))
		}
		module, err := moejs.Compile("runtime-tailwind.js", string(result.OutputFiles[0].Contents))
		if err != nil {
			return nil, fmt.Errorf("load Tailwind CSS compiler: %w", err)
		}
		return module, nil
	})
	return t
}

func (t *tailwindCompiler) version() (string, error) { return t.fingerprint() }

func (t *tailwindCompiler) generate(files map[string]string, theme, scope string) (string, error) {
	module, err := t.load()
	if err != nil {
		return "", err
	}
	hook, err := module.Hook("generate")
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rt := moejs.NewRuntime(moejs.Options{DisableDynamicCode: true, MemoryLimit: 96 << 20})
	root, err := os.OpenRoot(t.directory)
	if err != nil {
		return "", err
	}
	defer root.Close()
	readStyle := func(id, base string) (map[string]any, error) {
		if id == "runtime-theme" && base == "" {
			return map[string]any{"content": theme, "base": "runtime-theme", "path": "theme.css"}, nil
		}
		var file string
		switch id {
		case "tailwindcss":
			file = "index.css"
		case "tailwindcss/index.css", "tailwindcss/theme.css", "tailwindcss/preflight.css", "tailwindcss/utilities.css":
			file = strings.TrimPrefix(id, "tailwindcss/")
		default:
			if base != "tailwindcss" || !strings.HasPrefix(id, "./") {
				return nil, fmt.Errorf("unsupported runtime theme stylesheet %q", id)
			}
			file = strings.TrimPrefix(id, "./")
		}
		if !safePath(file) || path.Ext(file) != ".css" {
			return nil, fmt.Errorf("unsupported runtime theme stylesheet %q", id)
		}
		content, err := root.ReadFile(file)
		if err != nil {
			return nil, err
		}
		return map[string]any{"content": string(content), "base": "tailwindcss", "path": file}, nil
	}
	loader := rt.Function("loadStyle", 2, func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		style, err := readStyle(moejs.Arg(args, 0).String(), moejs.Arg(args, 1).String())
		if err != nil {
			return moejs.Undefined(), err
		}
		return rt.FromGo(style)
	})
	var css string
	err = rt.RunContext(ctx, func(rt *moejs.Runtime) error {
		if err := rt.SetGlobal("loadStyle", loader); err != nil {
			return err
		}
		if err := rt.Load(module); err != nil {
			return err
		}
		arg, err := rt.FromGo(styleCandidates(files))
		if err != nil {
			return err
		}
		value, err := rt.Call(hook, arg)
		if err != nil {
			return err
		}
		state, result, ok := moejs.PromiseResult(value)
		if !ok || state == moejs.PromisePending {
			return fmt.Errorf("Tailwind CSS compilation did not finish")
		}
		if state == moejs.PromiseRejected {
			message, err := rt.Get(result, "message")
			if err != nil {
				return err
			}
			var text string
			if err := rt.Unmarshal(message, &text); err != nil {
				return err
			}
			return fmt.Errorf("%s", text)
		}
		return rt.Unmarshal(result, &css)
	})
	if err != nil {
		return "", fmt.Errorf("generate runtime module stylesheet: %w", err)
	}
	if scope == "" {
		return css, nil
	}
	return scopeStyles(css, scope)
}

func styleCandidates(files map[string]string) []string {
	found := make(map[string]struct{})
	for name, text := range files {
		if !slices.Contains(codeExtensions, path.Ext(name)) {
			continue
		}
		start := -1
		group := byte(0)
		depth := 0
		quote := byte(0)
		add := func(end int) {
			if start >= 0 && depth == 0 {
				found[text[start:end]] = struct{}{}
			}
			start, depth, quote = -1, 0, 0
		}
		for i := 0; i < len(text); i++ {
			ch := text[i]
			if depth > 0 {
				if ch == '\\' {
					i++
					continue
				}
				if quote != 0 {
					if ch == quote {
						quote = 0
					}
					continue
				}
				switch ch {
				case '\'', '"':
					quote = ch
				case group:
					depth++
				case ']', ')':
					if (group == '[' && ch == ']') || (group == '(' && ch == ')') {
						depth--
					}
				case ' ', '\t', '\r', '\n':
					add(i)
				}
				continue
			}
			switch {
			case ch == '[' && i+1 < len(text) && !strings.ContainsRune("]'\"` \t\n\r{", rune(text[i+1])):
				if start == -1 {
					start = i
				}
				group, depth = '[', 1
			case ch == '(' && start >= 0 && i > 0 && text[i-1] == '-':
				group, depth = '(', 1
			case ch >= 0x80 || ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || strings.ContainsRune("-_:!./@%*", rune(ch)):
				if start == -1 {
					start = i
				}
			default:
				add(i)
			}
		}
		add(len(text))
	}
	if len(found) == 0 {
		return []string{}
	}
	return slices.Sorted(maps.Keys(found))
}

func scopeStyles(css, scope string) (string, error) {
	probe := api.Transform(":where("+scope+") .probe {}", api.TransformOptions{Loader: api.LoaderCSS, LogLevel: api.LogLevelSilent})
	if len(probe.Errors) != 0 || len(probe.Warnings) != 0 || strings.ContainsAny(scope, "{};") || cssDelimiter(scope, ")") != len(scope) {
		return "", fmt.Errorf("the style scope %q is not a selector", scope)
	}
	flat := api.Transform(css, api.TransformOptions{Loader: api.LoaderCSS, LogLevel: api.LogLevelSilent,
		Supported: map[string]bool{"nesting": false}, LegalComments: api.LegalCommentsNone})
	if len(flat.Errors) != 0 {
		return "", compileErrors(flat.Errors)
	}
	var output strings.Builder
	prefixSelectors(&output, string(flat.Code), ":where("+scope+") ")
	return output.String(), nil
}

// esbuild lowers nesting first, so only the selectors of ordinary style
// rules need a prefix. The scanner treats balanced CSS groups as single units.
func prefixSelectors(out *strings.Builder, css, prefix string) {
	for len(css) > 0 {
		index := cssDelimiter(css, ";{")
		if index == len(css) {
			out.WriteString(css)
			return
		}
		if css[index] == ';' {
			out.WriteString(css[:index+1])
			css = css[index+1:]
			continue
		}
		header := css[:index]
		name := strings.TrimSpace(header)
		body := css[index+1:]
		end := cssBlockEnd(body)
		if strings.HasPrefix(name, "@") {
			out.WriteString(header)
			out.WriteByte('{')
			at := name[:cssDelimiter(name, " \t\n\r(")]
			switch at {
			case "@media", "@supports", "@container", "@layer", "@scope", "@starting-style", "@document", "@-moz-document":
				prefixSelectors(out, body[:end], prefix)
			default:
				out.WriteString(body[:end])
			}
		} else {
			for {
				comma := cssDelimiter(header, ",")
				selector := header[:comma]
				trimmed := strings.TrimLeft(selector, " \t\r\n")
				out.WriteString(selector[:len(selector)-len(trimmed)])
				out.WriteString(prefix)
				out.WriteString(trimmed)
				if comma == len(header) {
					break
				}
				out.WriteByte(',')
				header = header[comma+1:]
			}
			out.WriteByte('{')
			out.WriteString(body[:end])
		}
		if end == len(body) {
			return
		}
		out.WriteByte('}')
		css = body[end+1:]
	}
}

func cssBlockEnd(css string) int {
	depth := 1
	for offset := 0; offset < len(css); {
		index := offset + cssDelimiter(css[offset:], "{}")
		if index == len(css) {
			break
		}
		if css[index] == '{' {
			depth++
		} else {
			depth--
			if depth == 0 {
				return index
			}
		}
		offset = index + 1
	}
	return len(css)
}

func cssDelimiter(css, delimiters string) int {
	var parens, brackets int
	var quote byte
	for i := 0; i < len(css); i++ {
		ch := css[i]
		if ch == '\\' {
			i++
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			continue
		}
		if parens == 0 && brackets == 0 && strings.IndexByte(delimiters, ch) >= 0 {
			return i
		}
		switch ch {
		case '\'', '"':
			quote = ch
		case '(':
			parens++
		case ')':
			parens--
		case '[':
			brackets++
		case ']':
			brackets--
		}
	}
	return len(css)
}
