package approvals

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/MoeForge/moejs/syntax"
	"nocobase.local/server/internal/approvals/functions"
)

func (s *service) functionProblems(ctx context.Context, def version) []object {
	var problems []object
	var available map[string]functions.View
	for _, file := range slices.Sorted(maps.Keys(def.Files)) {
		if !strings.HasPrefix(file, "hooks/") || !strings.HasSuffix(file, ".ts") || strings.Count(file, "/") != 1 {
			continue
		}
		if available == nil {
			available = map[string]functions.View{}
			for _, view := range s.functions.List() {
				available[view.Name] = view
			}
		}
		event := strings.TrimSuffix(strings.TrimPrefix(file, "hooks/"), ".ts")
		before := event == "beforeStart" || strings.HasSuffix(event, ".beforeAct")
		module, err := syntax.ParseModule(file, def.Files[file], syntax.Options{TypeScript: true, Stop: ctx.Err})
		if err != nil {
			problems = append(problems, object{"level": "error", "code": "HOOKS_COMPILE", "file": file, "message": "The hook source cannot be parsed."})
			continue
		}
		inspectHookCalls(module, func(name string, enqueue bool, pos int) {
			add := func(code, message string) {
				line, column := module.File.Position(pos)
				problems = append(problems, object{"level": "error", "code": code, "file": file, "message": message, "line": line, "column": column, "params": object{"moment": event}})
			}
			mode := "sync"
			if enqueue {
				mode = "async"
				if !s.canEnqueue() {
					add("FEATURE_UNAVAILABLE", "Function delivery requires a registered adapter.")
				}
				if before {
					add("HOOKS_TYPE", "Only post hooks can enqueue functions.")
				}
				if name == "" {
					return
				}
			}
			fn, found := available[name]
			if !found {
				if s.functions != nil || s.hookHost == nil {
					add("HOOKS_UNKNOWN_FUNCTION", fmt.Sprintf("Approval function %q is not registered.", name))
				}
				return
			}
			if fn.Delivery != "both" && fn.Delivery != mode && !(fn.Delivery == "" && !enqueue) {
				add("HOOKS_TYPE", "Invalid delivery mode for "+name+".")
			}
			if before && !fn.ReadOnly {
				add("HOOKS_FUNCTION_NOT_READONLY", fmt.Sprintf("Approval function %q is not read-only.", name))
			}
		})
	}
	return problems
}

func hookLiteral(node syntax.Node, computed bool) (string, bool) {
	switch n := node.(type) {
	case *syntax.Ident:
		return n.Name, !computed
	case *syntax.StringLit:
		return n.Value, true
	case *syntax.TemplateLit:
		if len(n.Exprs) == 0 {
			return n.Quasis[0].Cooked, true
		}
	}
	return "", false
}

// Resolve declarations by lexical binding. A local object with its own fn method
// or a parameter shadowing the hook context is not an application capability.
func walkHook(module *syntax.Module, visit func(*syntax.Function, func(syntax.Node) syntax.Node, func(syntax.Node) string)) {
	bindings := make(map[*syntax.Binding]syntax.Node)
	var exported syntax.Node
	syntax.Inspect(module, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.ExportDefault:
			exported = n.Decl
		case *syntax.Declarator:
			if id, ok := n.Target.(*syntax.Ident); ok {
				bindings[id.Binding] = n.Init
			}
		case *syntax.FuncDecl:
			if n.Func.Name != nil {
				bindings[n.Func.Name.Binding] = n.Func
			}
		}
		return true
	})
	resolve := func(node syntax.Node) syntax.Node {
		for depth := 0; depth <= len(bindings); depth++ {
			id, ok := node.(*syntax.Ident)
			if !ok || id.Binding == nil || bindings[id.Binding] == nil {
				break
			}
			node = bindings[id.Binding]
		}
		return node
	}
	declaration := resolve(exported)
	if call, ok := declaration.(*syntax.CallExpr); ok && len(call.Args) > 0 {
		declaration = resolve(call.Args[0])
	}
	obj, ok := declaration.(*syntax.ObjectLit)
	if !ok {
		return
	}
	for _, prop := range obj.Props {
		key, known := hookLiteral(prop.Key, prop.Computed)
		run, ok := resolve(prop.Value).(*syntax.Function)
		if !known || key != "run" || !ok || len(run.Params) == 0 {
			continue
		}
		ctx, _ := run.Params[0].(*syntax.Ident)
		isContext := func(expr syntax.Expr) bool {
			id, ok := resolve(expr).(*syntax.Ident)
			return ok && ctx != nil && id.Binding == ctx.Binding
		}
		methods := map[*syntax.Binding]string{}
		bind := func(pattern syntax.Pattern) {
			if group, ok := pattern.(*syntax.ObjectPattern); ok {
				for _, entry := range group.Props {
					if id, ok := entry.Value.(*syntax.Ident); ok {
						methods[id.Binding], _ = hookLiteral(entry.Key, entry.Computed)
					}
				}
			}
		}
		bind(run.Params[0])
		syntax.Inspect(run, func(node syntax.Node) bool {
			if decl, ok := node.(*syntax.Declarator); ok && isContext(decl.Init) {
				bind(decl.Target)
			}
			return true
		})
		visit(run, resolve, func(expr syntax.Node) string {
			switch value := resolve(expr).(type) {
			case *syntax.MemberExpr:
				if isContext(value.Object) {
					name, _ := hookLiteral(value.Prop, value.Computed)
					return name
				}
			case *syntax.Ident:
				return methods[value.Binding]
			}
			return ""
		})
	}
}

func inspectHookCalls(module *syntax.Module, visit func(string, bool, int)) {
	walkHook(module, func(run *syntax.Function, resolve func(syntax.Node) syntax.Node, member func(syntax.Node) string) {
		syntax.Inspect(run, func(node syntax.Node) bool {
			call, ok := node.(*syntax.CallExpr)
			if !ok {
				return true
			}
			method := member(call.Callee)
			if method == "fn" || method == "enqueue" {
				name, known, pos := "", false, call.Pos
				if len(call.Args) > 0 {
					name, known = hookLiteral(resolve(call.Args[0]), true)
					pos, _ = call.Args[0].Range()
				}
				if known || method == "enqueue" {
					visit(name, method == "enqueue", pos)
				}
			}
			return true
		})
	})
}
