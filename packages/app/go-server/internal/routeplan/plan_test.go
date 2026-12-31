package routeplan

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func endpoint(pattern, body string) Route {
	return Route{Pattern: pattern, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, body)
	})}
}

func guarded(header string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(header, "ran")
		next.ServeHTTP(w, r)
	})
}

func guard(pattern, header string) Route {
	return Route{Pattern: pattern, Middleware: func(next http.Handler) http.Handler {
		return guarded(header, next)
	}}
}

func contribution(owner string, routes ...Route) Router {
	return Router{Owner: owner, Routes: routes}
}

func TestOverridesKeepOrderAndMiddleware(t *testing.T) {
	parameter := endpoint("GET /api/users/{userId}", "plugin user")
	parameter.Handler = guarded("X-Plugin-Inline", parameter.Handler)
	auth := endpoint("POST /api/auth/{rest...}", "auth fallback")
	auth.Handler = guarded("X-Auth-Inline", auth.Handler)
	user := Route{Pattern: "GET /users/:id", Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") == "broken" {
			http.Error(w, "override mapped error", 422)
			return
		}
		fmt.Fprint(w, "override user "+r.PathValue("id"))
	})}
	pluginError := Route{Pattern: "GET /users/{userId}/errors", Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "plugin mapped error", http.StatusConflict)
	})}
	plan, err := Build(Input{
		Routers: []Router{
			contribution("users", guard("/users/*", "X-Plugin-Guard"), endpoint("GET /users/options", "options"),
				guard("GET /api/users/{userId}", "X-Plugin-Grouped"), parameter,
				endpoint("GET /users/{userId}/roles", "roles"), pluginError, endpoint("GET /users/*", "users fallback")),
			contribution("auth", guard("POST /api/auth/{rest...}", "X-Auth-Grouped"), auth, endpoint("GET /auth/*", "auth fallback")),
			contribution("@nocobase/app-server", endpoint("GET /swagger", "framework docs")),
		},
		Overrides: []Router{contribution("app", guard("GET /users/:id", "X-Override-Inline"), user,
			endpoint("POST /auth/sign-up/email", "override signup"), endpoint("GET /swagger", "app docs"))},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []OverriddenRoute{
		{Method: "GET", Path: "/users/:id", Owner: "app", Provider: "users"},
		{Method: "POST", Path: "/auth/sign-up/email", Owner: "app", Provider: "auth"},
		{Method: "GET", Path: "/swagger", Owner: "app", Provider: "@nocobase/app-server"},
	}
	if !reflect.DeepEqual(plan.Overridden, want) {
		t.Fatalf("overridden = %#v, want %#v", plan.Overridden, want)
	}
	mux := http.NewServeMux()
	if err := plan.Register(mux); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path, body string
		headers            []string
	}{
		{"GET", "/users/options", "options", []string{"X-Plugin-Guard"}},
		{"GET", "/users/7", "override user 7", []string{"X-Plugin-Guard", "X-Override-Inline"}},
		{"GET", "/users/a%2Fb", "override user a/b", []string{"X-Plugin-Guard", "X-Override-Inline"}},
		{"GET", "/users/7/roles", "roles", []string{"X-Plugin-Guard"}},
		{"GET", "/users/7/x/y", "users fallback", []string{"X-Plugin-Guard"}},
		{"POST", "/auth/sign-up/email", "override signup", nil},
		{"GET", "/auth/sign-up/email", "auth fallback", nil},
		{"POST", "/auth", "auth fallback", []string{"X-Auth-Inline", "X-Auth-Grouped"}},
		{"POST", "/auth/sign-in/email", "auth fallback", []string{"X-Auth-Inline", "X-Auth-Grouped"}},
		{"GET", "/swagger", "app docs", nil},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest(tc.method, "/api"+tc.path, nil))
			if w.Code != http.StatusOK || w.Body.String() != tc.body {
				t.Fatalf("response = %d %q, want 200 %q", w.Code, w.Body.String(), tc.body)
			}
			got := make(map[string]bool)
			for key := range w.Header() {
				if strings.HasPrefix(key, "X-") {
					got[key] = true
				}
			}
			want := make(map[string]bool)
			for _, key := range tc.headers {
				want[key] = true
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("middleware = %v, want %v", got, want)
			}
		})
	}
	for _, tc := range []struct {
		path string
		code int
		body string
	}{
		{"/users/broken", 422, "override mapped error\n"},
		{"/users/7/errors", http.StatusConflict, "plugin mapped error\n"},
	} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/api"+tc.path, nil))
		if w.Code != tc.code || w.Body.String() != tc.body {
			t.Errorf("%s: response = %d %q, want %d %q", tc.path, w.Code, w.Body.String(), tc.code, tc.body)
		}
	}
}

func TestRouteValidation(t *testing.T) {
	users := contribution("users", endpoint("GET /users/{userId}", "user"), endpoint("GET /users/*", "fallback"))
	user := endpoint("GET /users/:id", "override")
	forwarded := contribution("access", Route{Pattern: "GET /roles/{role}"}, Route{Pattern: "GET /unused"})
	forwarded.Mount = "/authorization"
	forwarded.Includes = func(path string) bool { return strings.HasPrefix(path, "/authorization/roles/") }
	own := contribution("app", endpoint("GET /reports/{reportId}", "report"))
	own.Own = true
	for _, tc := range []struct {
		name       string
		additional []Router
		overrides  []Router
		want       string
	}{
		{"use", nil, []Router{contribution("app", guard("*", "X-Guard"), user)}, "registers ALL /api/*, which is not one of its endpoints"},
		{"orphan middleware", nil, []Router{contribution("app", guard("GET /users/options", "X-Guard"), user)}, "registers GET /api/users/options, which is not one of its endpoints"},
		{"all", nil, []Router{contribution("app", endpoint("ALL *", "fallback"))}, "API route override ALL /api/* from app answers every method"},
		{"empty", nil, []Router{contribution("app")}, "API route override from app registers no endpoint"},
		{"duplicate override shape", nil, []Router{contribution("app", user, endpoint("GET /users/{other}", "also"))}, "which answer the same requests. An override registers one endpoint"},
		{"missing", nil, []Router{contribution("app", endpoint("POST /users/:id", "override"))}, "overrides nothing: no route answers POST /api/users/:id"},
		{"own", []Router{own}, []Router{contribution("app", endpoint("GET /reports/:id", "override"))}, "one of the application's own routes"},
		{"forwarded", nil, []Router{contribution("app", endpoint("GET /authorization/roles/:name", "override"))}, "which a plugin's dispatcher forwards requests to"},
		{"filtered forwarded", nil, []Router{contribution("app", endpoint("GET /authorization/unused", "override"))}, "overrides nothing: no route answers GET /api/authorization/unused"},
		{"other path before wildcard", nil, []Router{contribution("app", endpoint("GET /users/me", "override"))}, "is answered by GET /api/users/{userId} from users, a route with another path"},
		{"taken twice", nil, []Router{contribution("app", user), contribution("other", user)}, "GET /api/users/{userId} from users is overridden twice"},
		{"ordinary duplicate", []Router{contribution("app", user)}, nil, "Duplicate API route: GET /api/users/{userId} from users and GET /api/users/:id from app"},
		{"duplicate with all methods", []Router{contribution("app", endpoint("/users/:id", "all"))}, nil, "Duplicate API route: GET /api/users/{userId} from users and ALL /api/users/:id from app"},
		{"duplicate forwarded", []Router{contribution("app", endpoint("GET /authorization/roles/{name}", "native"))}, nil, "Duplicate API route: GET /api/authorization/roles/{name} from app and GET /api/authorization/roles/{role} from access"},
		{"duplicate within group", []Router{contribution("app", endpoint("GET /twice", "first"), endpoint("GET /twice", "again"))}, nil, "Duplicate API route: GET /api/twice from app and GET /api/twice from app"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := Build(Input{Routers: append([]Router{users}, tc.additional...), Forwarded: []Router{forwarded}, Overrides: tc.overrides})
			if plan != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Build() = %v, %v, want error containing %q", plan, err, tc.want)
			}
		})
	}
}

func TestContributionPriorityAcrossMuxPatterns(t *testing.T) {
	parameter := Route{Pattern: "GET /users/{name}/settings", Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.PathValue("name"))
	})}
	plan, err := Build(Input{Routers: []Router{contribution("plug", parameter,
		endpoint("GET /users/active/{section}", "active"), endpoint("GET /users/active/settings", "literal"),
		endpoint("POST /users/active/{section}", "post"))}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path, body, allow string
		code                      int
	}{
		{"GET", "/users/active/settings", "active", "", 200},
		{"GET", "/users/active/password", "active", "", 200},
		{"POST", "/users/active/settings", "post", "", 200},
		{"DELETE", "/users/active/password", "Method Not Allowed\n", "GET, HEAD, POST", 405},
	} {
		w := httptest.NewRecorder()
		plan.ServeHTTP(w, httptest.NewRequest(tc.method, "/api"+tc.path, nil))
		if w.Code != tc.code || w.Body.String() != tc.body || w.Header().Get("Allow") != tc.allow {
			t.Errorf("%s %s: got %d %q Allow=%q, want %d %q Allow=%q", tc.method, tc.path, w.Code, w.Body.String(), w.Header().Get("Allow"), tc.code, tc.body, tc.allow)
		}
	}
}

func TestAncestorMiddlewareRunsOnRoutingMisses(t *testing.T) {
	plan, err := Build(Input{Routers: []Router{contribution("plug",
		guard("/users/*", "X-Guard"), endpoint("GET /users/one", "user"))}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/api/users/absent", http.StatusNotFound},
		{"POST", "/api/users/one", http.StatusMethodNotAllowed},
	} {
		w := httptest.NewRecorder()
		plan.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.status || w.Header().Get("X-Guard") != "ran" {
			t.Errorf("%s %s: status = %d, guard = %q", tc.method, tc.path, w.Code, w.Header().Get("X-Guard"))
		}
	}
}

func TestForwardedEndpointsAreNeverMounted(t *testing.T) {
	forwarded := contribution("access", Route{Pattern: "GET /roles/{id}"})
	forwarded.Mount = "/authorization"
	plan, err := Build(Input{Forwarded: []Router{forwarded}})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	plan.ServeHTTP(w, httptest.NewRequest("GET", "/api/authorization/roles/1", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("forwarded endpoint status = %d, want 404", w.Code)
	}
}

func TestRegisterConflictIsAtomic(t *testing.T) {
	plan, err := Build(Input{Routers: []Router{contribution("plug", endpoint("GET /value", "planned"))}})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/api/", endpoint("", "existing").Handler)
	if err := plan.Register(mux); err == nil {
		t.Fatal("registration unexpectedly replaced existing routes")
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/value", nil))
	if w.Body.String() != "existing" {
		t.Fatalf("response = %q, want existing", w.Body.String())
	}
}
