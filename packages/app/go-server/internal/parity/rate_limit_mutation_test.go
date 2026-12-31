package parity

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPostgresRateLimitMutationParity(t *testing.T) {
	original, candidate, password := postgresMutationPair(t)
	exercise := func(t *testing.T, app testApp) []record {
		t.Helper()
		const settings = "authentication/settings"
		mutationRequest(t, app, "admin login", "POST", "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", "", 200)
		read := func() record {
			t.Helper()
			return mutationObject(t, mutationRequest(t, app, "read settings", "GET", settings, nil, "", "", 200), "data")
		}
		current := read()
		var results []record
		configure := func(enabled bool) {
			t.Helper()
			revision := mutationString(t, mutationObject(t, current, "configuration"), "revision")
			input := record{"revision": revision, "rateLimitEnabled": enabled, "rateLimitMax": 2, "rateLimitWindow": 30}
			mutationRequest(t, app, "configure rate limit", "PATCH", settings, input, fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()), "", 200)
			current = read()
			if mutationObject(t, current, "configuration")["revision"] == revision {
				t.Fatal("authentication revision did not advance")
			}
			limits := mutationObject(t, mutationObject(t, current, "security"), "rateLimit")
			for key, expected := range (record{"enabled": enabled, "max": float64(2), "window": float64(30)}) {
				if mutationObject(t, limits, key)["value"] != expected {
					t.Fatalf("unexpected effective %s after settings update", key)
				}
			}
			results = append(results, limits)
		}
		check := func(n, status int) {
			t.Helper()
			req, err := http.NewRequestWithContext(t.Context(), "GET", app.url+"/main/api/auth/ok", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d", n))
			res, err := app.client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			var body record
			if res.StatusCode != status || json.NewDecoder(res.Body).Decode(&body) != nil {
				t.Fatalf("auth/ok request %d returned %d, want %d with JSON", n, res.StatusCode, status)
			}
			if status == 429 {
				retry, err := strconv.Atoi(res.Header.Get("X-Retry-After"))
				if err != nil || retry < 1 || retry > 30 || body["message"] != "Too many requests. Please try again later." {
					t.Fatal("expected throttling response with a positive retry duration within the configured window")
				}
			}
			results = append(results, body)
		}
		configure(true)
		check(1, 200)
		check(2, 200)
		check(3, 429)
		session := mutationRequest(t, app, "independent session budget", "GET", "auth/get-session", nil, "", "", 200)
		if mutationObject(t, session, "session")["ipAddress"] != "127.0.0.1" {
			t.Fatal("expected session address of the direct peer")
		}
		configure(false)
		check(4, 200)
		return results
	}
	var want, got []record
	if t.Run("original", func(t *testing.T) { want = exercise(t, original) }) && t.Run("native", func(t *testing.T) { got = exercise(t, candidate) }) {
		for i, result := range want {
			if !reflect.DeepEqual(result, got[i]) {
				t.Errorf("rate limit step %d differs from original", i)
			}
		}
	}
}
