package approvals

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/MoeForge/moejs/syntax"
)

func versionAccess(ctx context.Context, files map[string]string) ([]object, error) {
	access := []object{}
	for _, file := range slices.Sorted(maps.Keys(files)) {
		if !strings.HasPrefix(file, "hooks/") || !strings.HasSuffix(file, ".ts") || strings.Count(file, "/") != 1 {
			continue
		}
		module, err := syntax.ParseModule(file, files[file], syntax.Options{TypeScript: true, Stop: ctx.Err})
		if err != nil {
			return nil, err
		}
		walkHook(module, func(run *syntax.Function, resolve func(syntax.Node) syntax.Node, member func(syntax.Node) string) {
			method := func(node syntax.Node) (syntax.Node, string) {
				m, ok := resolve(node).(*syntax.MemberExpr)
				if !ok || m.Computed {
					return nil, ""
				}
				name, _ := hookLiteral(m.Prop, false)
				return m.Object, name
			}
			receiver := func(node syntax.Node) (syntax.Node, string, string) {
				call, ok := resolve(node).(*syntax.CallExpr)
				if !ok {
					return nil, "", ""
				}
				owner, name := method(call.Callee)
				key := "*"
				if len(call.Args) > 0 {
					if value, literal := hookLiteral(resolve(call.Args[0]), true); literal {
						key = value
					}
				}
				return owner, name, key
			}
			handle := func(node syntax.Node) (connection, collection string, outbox, ok bool) {
				if node == nil {
					return
				}
				owner, op, name := receiver(node)
				if op == "repository" || op == "outbox" {
					node, collection, outbox = owner, name, op == "outbox"
				}
				connection = "main"
				if db, method, key := receiver(node); method == "connection" {
					node, connection = db, key
				}
				ok = member(node) == "db"
				return
			}
			unknown := false
			syntax.Inspect(run, func(node syntax.Node) bool {
				switch n := node.(type) {
				case *syntax.CallExpr:
					owner, name := method(n.Callee)
					if connection, collection, outbox, ok := handle(owner); ok && collection != "" {
						item := object{"connection": connection, "collection": collection, "method": name}
						if connection == "*" || collection == "*" {
							item["dynamic"] = true
						}
						if outbox {
							item["viaOutbox"] = true
						}
						access = append(access, item)
					}
					for _, arg := range n.Args {
						if _, _, _, ok := handle(arg); ok {
							unknown = true
						}
					}
				case *syntax.MemberExpr:
					if n.Computed {
						if _, _, _, ok := handle(n.Object); ok {
							unknown = true
						}
					}
				}
				return true
			})
			if unknown {
				access = append(access, object{"connection": "*", "collection": "*", "dynamic": true})
			}
		})
	}
	return access, nil
}
