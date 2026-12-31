// Package routeplan validates route contributions and resolves overrides before mounting them.
package routeplan

import (
	"fmt"
	"net/http"
	"strings"
)

// Route is an endpoint or middleware registration. Inline middleware can wrap
// Handler directly or precede it with the same method and path in its Router.
// A forwarded endpoint may provide its pattern alone.
type Route struct {
	Pattern    string
	Handler    http.Handler
	Middleware func(http.Handler) http.Handler
}

// Router groups a contribution's registrations in order. Mount and Includes
// describe the paths a runtime dispatcher forwards to a forwarded contribution.
type Router struct {
	Owner    string
	Own      bool
	Mount    string
	Includes func(path string) bool
	Routes   []Route
}

type Input struct {
	Routers   []Router
	Forwarded []Router
	Overrides []Router
	Prefix    string
}

type OverriddenRoute struct {
	Method   string
	Path     string
	Owner    string
	Provider string
}

type Plan struct {
	Overridden []OverriddenRoute
	anchor     string
	handler    http.Handler
}

// Register mounts an already validated plan as a single ServeMux registration.
// Give the plan all contributions whose ownership or priority it must resolve.
func (p *Plan) Register(mux *http.ServeMux) error {
	return register(mux, p.anchor, p.handler)
}

// ServeHTTP serves the planned routes directly, including their native path values.
func (p *Plan) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.handler.ServeHTTP(w, r)
}

type entry struct {
	pattern
	group      int
	owner      string
	own        bool
	forwarded  bool
	handler    http.Handler
	middleware func(http.Handler) http.Handler
}

type placement struct {
	instead *entry
	ahead   []*entry
	reached bool
}

type routeKey struct{ method, path string }

type slot struct {
	group int
	routeKey
}

func (e *entry) slot() slot {
	return slot{e.group, routeKey{e.method, e.path}}
}

func (e *entry) isEndpoint() bool {
	return e.middleware == nil
}

const overrideShape = "An override registers one endpoint per route with all of its middleware inline on that route: no use(), no wildcard all() and no middleware on another path."

func (e *entry) describe(prefix string) string {
	return fmt.Sprintf("%s %s%s from %s", e.method, prefix, e.path, e.owner)
}

func entriesOf(router Router, prefix string, forwarded bool) ([]*entry, error) {
	var entries []*entry
	for _, route := range router.Routes {
		p, err := parsePattern(route.Pattern, prefix, router.Mount)
		if err != nil {
			return nil, fmt.Errorf("API route from %s: %w", router.Owner, err)
		}
		if router.Includes != nil && !router.Includes(p.path) {
			continue
		}
		if (route.Handler != nil && route.Middleware != nil) ||
			(!forwarded && route.Handler == nil && route.Middleware == nil) {
			return nil, fmt.Errorf("API route %s from %s must have exactly one handler or middleware", route.Pattern, router.Owner)
		}
		if err := register(http.NewServeMux(), p.native, http.NotFoundHandler()); err != nil {
			return nil, fmt.Errorf("API route %s from %s: %w", route.Pattern, router.Owner, err)
		}
		entries = append(entries, &entry{
			pattern: p, owner: router.Owner, own: router.Own, forwarded: forwarded,
			handler: route.Handler, middleware: route.Middleware,
		})
	}
	return entries, nil
}

func checkDuplicates(registered []*entry, prefix string) error {
	byPattern := make(map[string][]*entry)
	for _, route := range registered {
		if !route.isEndpoint() {
			continue
		}
		for _, earlier := range byPattern[route.key] {
			if methodsOverlap(earlier.method, route.method) {
				return fmt.Errorf("Duplicate API route: %s and %s answer the same requests. Only the first would ever run; remove or rename one of them. To change a plugin's route, take it over with `nocobase plugin eject <package> <operationId>` and edit the copy rather than registering the route again.", earlier.describe(prefix), route.describe(prefix))
			}
		}
		byPattern[route.key] = append(byPattern[route.key], route)
	}
	return nil
}

func overrideEndpoints(router Router, prefix string) ([]*entry, error) {
	entries, err := entriesOf(router, prefix, false)
	if err != nil {
		return nil, err
	}
	byPattern := make(map[routeKey]*entry)
	inline := make(map[routeKey]*entry)
	var endpoints []*entry
	for _, route := range entries {
		if !route.isEndpoint() {
			continue
		}
		if route.method == "ALL" {
			return nil, fmt.Errorf("API route override %s answers every method. %s", route.describe(prefix), overrideShape)
		}
		key := routeKey{route.method, route.key}
		if earlier := byPattern[key]; earlier != nil {
			return nil, fmt.Errorf("API route override from %s registers %s %s%s and %s %s%s, which answer the same requests. %s", router.Owner, earlier.method, prefix, earlier.path, route.method, prefix, route.path, overrideShape)
		}
		byPattern[key] = route
		inline[routeKey{route.method, route.path}] = route
		endpoints = append(endpoints, route)
	}
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("API route override from %s registers no endpoint. %s", router.Owner, overrideShape)
	}
	for _, route := range entries {
		if route.middleware != nil && inline[routeKey{route.method, route.path}] == nil {
			return nil, fmt.Errorf("API route override from %s registers %s %s%s, which is not one of its endpoints. %s", router.Owner, route.method, prefix, route.path, overrideShape)
		}
	}
	clear(inline)
	for i := len(entries) - 1; i >= 0; i-- {
		route := entries[i]
		key := routeKey{route.method, route.path}
		if route.isEndpoint() {
			inline[key] = route
		} else if endpoint := inline[key]; endpoint != nil {
			endpoint.handler = route.middleware(endpoint.handler)
		}
	}
	return endpoints, nil
}

func targetOf(endpoint *entry, registered []*entry) (target *entry, same bool) {
	for _, route := range registered {
		if route.isEndpoint() && route.method == endpoint.method && route.key == endpoint.key {
			return route, true
		}
	}
	parts := endpoint.sample()
	for _, route := range registered {
		if !route.forwarded && route.isEndpoint() && methodsOverlap(route.method, endpoint.method) && route.matches(parts) {
			return route, false
		}
	}
	return nil, false
}

// Build validates mounted and forwarded routes, then applies overrides in place.
// Forwarded routes contribute ownership metadata but are served by their dispatcher.
func Build(input Input) (*Plan, error) {
	prefix := input.Prefix
	if prefix == "" {
		prefix = "/api"
	}
	prefix = strings.TrimSuffix(prefix, "/")
	var mounted, forwarded []*entry
	for i, router := range input.Routers {
		if router.Owner == "" {
			router.Owner = fmt.Sprintf("route contribution #%d", i+1)
		}
		entries, err := entriesOf(router, prefix, false)
		if err != nil {
			return nil, err
		}
		for _, route := range entries {
			route.group = i
		}
		mounted = append(mounted, entries...)
	}
	for _, router := range input.Forwarded {
		entries, err := entriesOf(router, prefix, true)
		if err != nil {
			return nil, err
		}
		forwarded = append(forwarded, entries...)
	}
	registered := append(mounted, forwarded...)
	if err := checkDuplicates(registered, prefix); err != nil {
		return nil, err
	}
	for i, earlier := range mounted {
		if !earlier.isEndpoint() || !earlier.catchAll {
			continue
		}
		for _, route := range mounted[i+1:] {
			if earlier.owner != route.owner && patternsOverlap(earlier.pattern, route.pattern) {
				return nil, fmt.Errorf("wildcard %s would intercept %s before its middleware", earlier.describe(prefix), route.describe(prefix))
			}
		}
	}
	plan := &Plan{anchor: prefix + "/", Overridden: []OverriddenRoute{}}
	placements := make(map[slot]*placement)
	taken := make(map[routeKey]*entry)
	for i, router := range input.Overrides {
		if router.Owner == "" {
			router.Owner = fmt.Sprintf("API route override #%d", i+1)
		}
		endpoints, err := overrideEndpoints(router, prefix)
		if err != nil {
			return nil, err
		}
		for _, endpoint := range endpoints {
			target, same := targetOf(endpoint, registered)
			described := endpoint.describe(prefix)
			request := endpoint.method + " " + prefix + endpoint.path
			if target == nil {
				return nil, fmt.Errorf("API route override %s overrides nothing: no route answers %s. A plugin upgrade may have renamed or removed the route; compare the override with the plugin's current source (nocobase plugin eject --status), or remove it.", described, request)
			}
			targetDescription := target.describe(prefix)
			if !same && !target.catchAll {
				return nil, fmt.Errorf("API route override %s overrides nothing: %s is answered by %s, a route with another path. An override has the method and path of the route it replaces; only under a catch-all route such as /auth/* does it take a single path.", described, request, targetDescription)
			}
			if target.own {
				return nil, fmt.Errorf("API route override %s targets %s, one of the application's own routes. Change the application's route where it is defined.", described, targetDescription)
			}
			if target.forwarded {
				return nil, fmt.Errorf("API route override %s targets %s, which a plugin's dispatcher forwards requests to. Only a route the application mounts itself can be overridden.", described, targetDescription)
			}
			key := routeKey{endpoint.method, endpoint.key}
			if earlier := taken[key]; earlier != nil {
				if same {
					request = targetDescription
				}
				return nil, fmt.Errorf("%s is overridden twice, by %s and by %s. An endpoint is overridden once; remove one of the overrides.", request, earlier.describe(prefix), described)
			}
			taken[key] = endpoint
			keySlot := target.slot()
			where := placements[keySlot]
			if where == nil {
				where = &placement{}
				placements[keySlot] = where
			}
			if same {
				where.instead = endpoint
			} else {
				where.ahead = append(where.ahead, endpoint)
			}
			plan.Overridden = append(plan.Overridden, OverriddenRoute{
				Method: endpoint.method, Path: endpoint.path, Owner: endpoint.owner, Provider: target.owner,
			})
		}
	}
	var routes []*entry
	for _, route := range mounted {
		if where := placements[route.slot()]; where != nil {
			if !where.reached {
				where.reached = true
				routes = append(routes, where.ahead...)
				if where.instead != nil {
					routes = append(routes, where.instead)
				}
			}
			if where.instead != nil {
				continue
			}
		}
		routes = append(routes, route)
	}
	for _, route := range routes {
		if route.isEndpoint() && (route.path == "" || (route.bare != "" && len(route.segments) == strings.Count(prefix, "/")+1)) {
			plan.anchor = "/"
			break
		}
	}
	plan.handler = buildHandler(routes)
	return plan, nil
}

func register(mux *http.ServeMux, pattern string, handler http.Handler) (err error) {
	defer func() {
		if failure := recover(); failure != nil {
			err = fmt.Errorf("register %q: %v", pattern, failure)
		}
	}()
	mux.Handle(pattern, handler)
	return nil
}
