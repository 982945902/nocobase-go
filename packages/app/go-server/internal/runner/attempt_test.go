package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func exerciseRecovery(t *testing.T, ctx context.Context, store Store, settings Settings, c connection, db *sql.DB, enqueue func(string) string, spec string) {
	t.Helper()
	api, err := newAPI(c.Server, c.RunnerKey)
	if err != nil {
		t.Fatal(err)
	}
	defer api.http.CloseIdleConnections()
	l := &link{connection: c, api: api}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	d := daemon{store: store, settings: settings, log: log}
	id := enqueue("recover without restarting the plugin")
	var claim claimResponse
	if err = api.post(ctx, "/claim", fields{"free": 1, "tools": fields{"codex": 1}}, &claim); err != nil || len(claim.Runs) != 1 || claim.Runs[0].Run.ID != id {
		t.Fatal("recovery claim missing", err)
	}
	offer := claim.Runs[0]
	work, err := d.beginAttempt(l, id, false, offer.Run.Attempt, offer.Run.FirstSeq)
	if err != nil {
		t.Fatal(err)
	}
	defer work.guard.Close()
	w, err := store.prepare(ctx, c.Registration, Plugin{}, offer)
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	if w.private != work.private {
		t.Fatal("attempt and credentials are not bound to the same directory")
	}
	if err = work.post(ctx, "start", fields{"workDir": w.path, "adapter": fields{"kind": "codex"}, "acceptsInput": true}, nil); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(w.path, "retained.txt")
	if err = os.WriteFile(marker, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	seq := offer.Run.FirstSeq
	batch := []event{{Seq: seq, At: stamp(), Type: "text", Content: "before restart"}}
	if len(offer.Inputs) == 0 {
		t.Fatal("recovery input missing")
	}
	if state, err := work.deliver(ctx, batch, []string{offer.Inputs[0].ID}, seq+1); err != nil || state.Accepted != 1 {
		t.Fatal("event not accepted", err)
	}
	record, err := os.ReadFile(filepath.Join(work.dir, "record.json"))
	if err != nil || bytes.Contains(record, []byte(c.RunnerKey)) || bytes.Contains(record, []byte(offer.CLI.Credential.Content["token"].(string))) {
		t.Fatal("claim material leaked to recovery record", err)
	}
	if err = d.recoverAttempts(ctx, []*link{l}); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(w.credential); err != nil {
		t.Fatal("recovery removed an active credential", err)
	}
	if err = work.guard.Close(); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO ag_jobs(id,kind,executor,actor_user_id,via,spec,status,runner_id,attempt,cancel_requested_at,lease_expires_at,created_at,updated_at) VALUES('interrupted-job','build','build','actor','runner',?,'running',?,2,?,?,?,?)`, spec, c.RunnerID, stamp(), time.Now().UTC().Add(time.Minute).Format(time.RFC3339Nano), stamp(), stamp())
	job, err := d.beginAttempt(l, "interrupted-job", true, 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer job.guard.Close()
	if err = os.Mkdir(job.private, 0700); err != nil {
		t.Fatal(err)
	}
	if err = job.guard.Close(); err != nil {
		t.Fatal(err)
	}
	stale, err := d.beginAttempt(l, id, false, offer.Run.Attempt+1, seq)
	if err != nil {
		t.Fatal(err)
	}
	defer stale.guard.Close()
	for _, op := range []string{"start", "lease", "events", "complete", "fail", "cancelAck"} {
		if err = stale.post(ctx, op, fields{}, nil); !hasReason(err, "LEASE_LOST") {
			t.Fatalf("stale %s not fenced: %v", op, err)
		}
	}
	if err = stale.guard.Close(); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- store.Run(runCtx, settings, log) }()
	defer cancel()
	waitStatus(t, ctx, db, id, "failed")
	waitJob(t, ctx, db, "interrupted-job", "cancelled")
	cancel()
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	var count, prior, orphan int
	if err = db.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER(WHERE content='before restart'),count(*) FILTER(WHERE type='status' AND content LIKE 'The runner restarted%') FROM ag_run_events WHERE run_id=?`, id).Scan(&count, &prior, &orphan); err != nil || count != 2 || prior != 1 || orphan != 1 {
		t.Fatalf("event replay count=%d prior=%d orphan=%d: %v", count, prior, orphan, err)
	}
	var reason string
	if err = db.QueryRowContext(ctx, `SELECT failure_reason FROM ag_runs WHERE id=?`, id).Scan(&reason); err != nil || reason != "leaseExpired" {
		t.Fatal("incorrect restart failure", reason, err)
	}
	for _, path := range []string{work.private, work.dir, job.private, job.dir, stale.dir} {
		if _, err = os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("completed attempt files survived recovery", err)
		}
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "keep" {
		t.Fatal("task files lost on restart", err)
	}
}

func TestInterruptedWork(t *testing.T) {
	ctx := t.Context()
	base := t.TempDir()
	s, err := NewStore(filepath.Join(base, "state"), filepath.Join(base, "code"))
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != runnerRoute+"/runs/local/events" {
			t.Error("unexpected recovery destination")
			w.WriteHeader(400)
			return
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusConflict)
		io.WriteString(w, `{"error":{"reason":"LEASE_LOST"}}`)
	}))
	defer server.Close()
	api, err := newAPI(server.URL, rand.Text())
	if err != nil {
		t.Fatal(err)
	}
	defer api.http.CloseIdleConnections()
	l := &link{connection: connection{Registration: Registration{Key: "app", RunnerID: "local-runner"}}, api: api}
	d := daemon{store: s, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	interrupted := func(id string) *workAttempt {
		t.Helper()
		work, err := d.beginAttempt(l, id, false, 1, 1)
		if err != nil {
			t.Fatal(err)
		}
		if err = work.guard.Close(); err != nil {
			t.Fatal(err)
		}
		if err = os.Mkdir(work.private, 0700); err != nil {
			t.Fatal(err)
		}
		return work
	}
	w := interrupted("local")
	unregistered := interrupted("gone")
	outside := filepath.Join(base, "keep")
	if err = os.WriteFile(outside, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(outside, filepath.Join(w.private, "external")); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(w.dir, filepath.Join(filepath.Dir(w.dir), "foreign")); err != nil {
		t.Fatal(err)
	}
	replacement := *l
	replacement.RunnerID = "replacement"
	if err = d.recoverAttempts(ctx, []*link{&replacement}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{w.private, unregistered.private, w.dir, unregistered.dir} {
		if _, err = os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("stale registration retained files", err)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("sent prior attempt to replacement registration")
	}
	w = interrupted("local")
	for i := range 3 {
		if err = d.recoverAttempts(ctx, []*link{l}); err != nil {
			t.Fatal(err)
		}
		if _, err = os.Stat(w.private); !os.IsNotExist(err) {
			t.Fatal("offline reporting kept private material", err)
		}
		if _, err = os.Stat(w.dir); i == 0 && err != nil || i != 0 && !os.IsNotExist(err) {
			t.Fatal("wrong transient/lost lease handling", i, err)
		}
	}
	if _, err = os.Stat(outside); err != nil || calls.Load() != 2 {
		t.Fatal("unsafe removal or repeated report", calls.Load(), err)
	}
}
