package parity

import (
	"context"
	"database/sql"
	_ "embed"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

//go:embed testdata/shared-session-original.mjs
var sharedSessionOriginal []byte

func TestPostgresSharedSessionMutationParity(t *testing.T) {
	dist := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST")
	socket := os.Getenv("NOCOBASE_TEST_CACHE_REDIS_SOCKET")
	if dist == "" || socket == "" || os.Getenv("NB_EXTENSION_PG_DIST") == "" || os.Getenv("NB_DATABASE_TEST_PG_HOST") == "" || os.Getenv("NB_DATABASE_TEST_PG_USERNAME") == "" {
		t.Skip("requires paired PostgreSQL distributions and a private Redis Unix socket")
	}
	if info, err := os.Stat(socket); !filepath.IsAbs(socket) || err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatal("private Redis Unix socket unavailable")
	}
	t.Setenv("NB_EXTENSION_PG_REFERENCE_DIST", originalServerOverlay(t, dist, sharedSessionOriginal))

	for _, mode := range []struct {
		name, storage string
		storeInDB     bool
	}{
		{"hybrid", "database", true},
		{"shared-only", "cache", false},
	} {
		t.Run(mode.name, func(t *testing.T) {
			provider := "session-parity-" + uuid.NewString()
			cleanupSharedSessionCache(t, socket, provider)
			original, native, password, databases := postgresMutationPairWithConfig(t, record{
				"auth": record{"session": record{"storeSessionInDatabase": mode.storeInDB}},
				"caching": record{"default": provider, "providers": record{
					provider: record{"driver": "redis", "connection": record{"path": socket}},
				}},
			}, "")
			runSessionMutationParity(t, func(t *testing.T, originalSide bool) map[string]record {
				app, dsn := native, databases[1]
				if originalSide {
					app, dsn = original, databases[0]
				}
				db, err := sql.Open("pgx", dsn.String())
				if err != nil {
					t.Fatal("could not configure session table query")
				}
				t.Cleanup(func() { db.Close() })
				out := exerciseSessionMutations(t, app, password, func(step, userID string, tokens ...string) {
					var count, matching int
					err := db.QueryRowContext(t.Context(), `
						SELECT count(*), count(*) FILTER (WHERE "token" = ANY($2::text[]))
						FROM "session" WHERE "user_id" = $1`, userID, tokens).Scan(&count, &matching)
					if err != nil {
						t.Fatalf("%s: could not query PostgreSQL session rows", step)
					}
					want := 0
					if mode.storeInDB {
						want = len(tokens)
					}
					if count != want || matching != want {
						t.Fatalf("%s: PostgreSQL session row count = %d (%d current), want %d", step, count, matching, want)
					}
				})
				settings := mutationObject(t, mutationRequest(t, app, "read authentication settings", http.MethodGet,
					"authentication/settings", nil, "", "", 200), "data")
				storage := mutationObject(t, mutationObject(t, settings, "session"), "storage")
				if storage["value"] != mode.storage {
					t.Fatalf("authentication settings did not report %s session storage", mode.storage)
				}
				return out
			})
		})
	}
}

func originalServerOverlay(t *testing.T, dist string, launcher []byte) string {
	t.Helper()
	original, err := filepath.Abs(dist)
	if err != nil {
		t.Fatal("could not resolve original distribution")
	}
	overlay := t.TempDir()
	if err := os.Mkdir(filepath.Join(overlay, "server"), 0700); err != nil {
		t.Fatal("could not create original launcher directory")
	}
	for name, target := range map[string]string{
		"original":     original,
		"cli":          filepath.Join(original, "cli"),
		"node_modules": filepath.Join(original, "node_modules"),
	} {
		if err := os.Symlink(target, filepath.Join(overlay, name)); err != nil {
			t.Fatal("could not link the original distribution into the fixture")
		}
	}
	if err := os.WriteFile(filepath.Join(overlay, "server", "standalone.js"), launcher, 0600); err != nil {
		t.Fatal("could not write the original server launcher")
	}
	return overlay
}

func cleanupSharedSessionCache(t *testing.T, socket, provider string) {
	t.Helper()
	client := redis.NewClient(&redis.Options{Network: "unix", Addr: socket, MaxRetries: -1})
	if err := client.Ping(t.Context()).Err(); err != nil {
		client.Close()
		t.Fatal("could not connect to the private Redis socket")
	}
	t.Cleanup(func() {
		defer client.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// Delete only this fixture's keys and keep keys containing session tokens on Redis.
		const removePage = `
			local page = redis.call('SCAN', ARGV[1], 'MATCH', ARGV[2], 'COUNT', 100)
			for _, key in ipairs(page[2]) do redis.call('UNLINK', key) end
			return page[1]`
		cursor := "0"
		for {
			next, err := client.Eval(ctx, removePage, nil, cursor, "*:"+provider+":*").Text()
			if err != nil {
				t.Error("could not clean up fixture Redis keys")
				return
			}
			if next == "0" {
				return
			}
			cursor = next
		}
	})
}
