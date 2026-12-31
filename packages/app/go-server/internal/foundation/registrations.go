package foundation

import (
	"fmt"
	"os"
	"strings"

	"github.com/MoeForge/moejs/syntax"
)

// registrations reads the default application's static composition array, resolving
// each registration through its import binding without running TypeScript code.
func registrations(path string, entry surface, factory string) ([]string, error) {
	code, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	module, err := syntax.ParseModule(path, string(code), syntax.Options{TypeScript: true})
	if err != nil {
		return nil, err
	}
	factories := make(map[*syntax.Binding]bool)
	imports := make(map[*syntax.Binding]string, len(module.Imports))
	for _, binding := range module.Imports {
		if binding.Name == factory {
			factories[binding.Binding] = true
		}
		specifier := module.Requests[binding.Request].Specifier
		name, ok := strings.CutSuffix(specifier, "/"+string(entry))
		if ok && pluginPackageName.MatchString(name) {
			imports[binding.Binding] = name
		}
	}
	call, ok := defaultInitializer(module).(*syntax.CallExpr)
	if !ok || len(call.Args) != 1 {
		return nil, fmt.Errorf("expected a default %s composition in %s", factory, path)
	}
	callee, ok := call.Callee.(*syntax.Ident)
	if !ok || !factories[callee.Binding] {
		return nil, fmt.Errorf("expected a default %s composition in %s", factory, path)
	}
	array, ok := call.Args[0].(*syntax.ArrayLit)
	if !ok {
		return nil, fmt.Errorf("expected an array literal in %s", path)
	}

	seen := make(map[string]bool, len(array.Elems))
	var names []string
	for _, expression := range array.Elems {
		if call, ok := expression.(*syntax.CallExpr); ok {
			expression = call.Callee
		}
		identifier, ok := expression.(*syntax.Ident)
		if !ok {
			return nil, fmt.Errorf("unsupported %s registration in %s", entry, path)
		}
		name := imports[identifier.Binding]
		if name != "" && !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	return names, nil
}

func defaultInitializer(module *syntax.Module) syntax.Expr {
	var binding *syntax.Binding
	for _, statement := range module.Body {
		switch declaration := statement.(type) {
		case *syntax.ExportDefault:
			if identifier, ok := declaration.Decl.(*syntax.Ident); ok {
				binding = identifier.Binding
			} else {
				expression, _ := declaration.Decl.(syntax.Expr)
				return expression
			}
		case *syntax.ExportNamed:
			if declaration.Source == nil {
				for _, specifier := range declaration.Specs {
					if specifier.Exported.Name == "default" {
						binding = specifier.Local.Binding
					}
				}
			}
		}
	}
	if binding == nil {
		return nil
	}
	for _, statement := range module.Body {
		if declaration, ok := statement.(*syntax.VarDecl); ok {
			for _, value := range declaration.Decls {
				if name, ok := value.Target.(*syntax.Ident); ok && name.Binding == binding {
					return value.Init
				}
			}
		}
	}
	return nil
}
