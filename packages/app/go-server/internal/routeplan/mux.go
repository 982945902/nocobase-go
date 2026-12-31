package routeplan

import (
	"net/http"
	"sort"
	"strings"
)

type dispatchRoute struct {
	*entry
	before []*dispatchRoute
	inline *http.ServeMux
}

func (d *dispatchRoute) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if len(d.before) != 0 {
		parts := requestParts(r)
		for _, earlier := range d.before {
			methodMatches := earlier.method == "ALL" || earlier.method == r.Method ||
				(r.Method == http.MethodHead && d.method == http.MethodGet && earlier.method == http.MethodGet)
			if methodMatches && earlier.matches(parts) {
				earlier.inline.ServeHTTP(w, r)
				return
			}
		}
	}
	d.handler.ServeHTTP(w, r)
}

func buildHandler(entries []*entry) http.Handler {
	layers := []*http.ServeMux{http.NewServeMux()}
	var endpoints []*dispatchRoute
	var middleware []*entry
	for _, route := range entries {
		if route.middleware != nil {
			middleware = append(middleware, route)
			continue
		}
		// Keep a separate handler for invoking this endpoint without reapplying
		// precedence. Its mux also binds this endpoint's own wildcard names.
		routeCopy := *route
		routeCopy.handler = applyMiddleware(route.handler, route, middleware)
		dispatch := &dispatchRoute{entry: &routeCopy}
		for _, earlier := range endpoints {
			if patternsOverlap(earlier.pattern, route.pattern) {
				if earlier.inline == nil {
					earlier.inline = http.NewServeMux()
					earlier.inline.Handle(earlier.native, earlier.handler)
					if earlier.bare != "" {
						earlier.inline.Handle(earlier.bare, earlier.handler)
					}
				}
				dispatch.before = append(dispatch.before, earlier)
			}
		}
		endpoints = append(endpoints, dispatch)
		layers = registerLayer(layers, route.native, dispatch)
		if route.bare != "" {
			layers = registerLayer(layers, route.bare, dispatch)
		}
	}
	if len(layers) == 1 && len(middleware) == 0 {
		return layers[0]
	}
	mux := &layeredMux{layers: layers, endpoints: endpoints}
	mux.fallback = applyMiddleware(http.HandlerFunc(mux.serveMiss), nil, middleware)
	return mux
}

func registerLayer(layers []*http.ServeMux, pattern string, handler http.Handler) []*http.ServeMux {
	for _, layer := range layers {
		if register(layer, pattern, handler) == nil {
			return layers
		}
	}
	layer := http.NewServeMux()
	layer.Handle(pattern, handler)
	return append(layers, layer)
}

func applyMiddleware(handler http.Handler, route *entry, registered []*entry) http.Handler {
	for i := len(registered) - 1; i >= 0; i-- {
		guard := registered[i]
		if route != nil && !patternsOverlap(guard.pattern, route.pattern) {
			continue
		}
		next := handler
		wrapped := guard.middleware(next)
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if (guard.method == "ALL" || guard.method == r.Method ||
				(guard.method == http.MethodGet && r.Method == http.MethodHead)) && guard.matches(requestParts(r)) {
				wrapped.ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	return handler
}

// ServeMux rejects overlapping patterns when neither is more specific.
// Separate native layers keep both patterns and use contribution order when
// they overlap, with the same path value binding as other endpoints.
type layeredMux struct {
	layers    []*http.ServeMux
	endpoints []*dispatchRoute
	fallback  http.Handler
}

func (m *layeredMux) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var redirect *http.ServeMux
	for _, layer := range m.layers {
		handler, pattern := layer.Handler(r)
		if _, ok := handler.(*dispatchRoute); ok {
			layer.ServeHTTP(w, r)
			return
		}
		if pattern != "" && redirect == nil {
			redirect = layer
		}
	}
	if redirect != nil {
		redirect.ServeHTTP(w, r)
		return
	}
	m.fallback.ServeHTTP(w, r)
}

func (m *layeredMux) serveMiss(w http.ResponseWriter, r *http.Request) {
	if len(m.layers) == 1 {
		m.layers[0].ServeHTTP(w, r)
		return
	}
	parts := requestParts(r)
	allowed := make(map[string]bool)
	for _, endpoint := range m.endpoints {
		if endpoint.matches(parts) {
			allowed[endpoint.method] = true
		}
	}
	if allowed[http.MethodGet] {
		allowed[http.MethodHead] = true
	}
	if len(allowed) == 0 {
		http.NotFound(w, r)
		return
	}
	methods := make([]string, 0, len(allowed))
	for method := range allowed {
		methods = append(methods, method)
	}
	sort.Strings(methods)
	w.Header().Set("Allow", strings.Join(methods, ", "))
	http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
}
