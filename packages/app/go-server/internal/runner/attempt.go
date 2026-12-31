package runner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Store only routing identities and the last sanitized batch. Replaying an acknowledged
// batch is safe: the application deduplicates by work id and event sequence.
type workRecord struct {
	Key     string          `json:"key"`
	Runner  string          `json:"runner"`
	ID      string          `json:"id"`
	Job     bool            `json:"job"`
	Attempt int             `json:"attempt"`
	Next    int             `json:"next"`
	Events  json.RawMessage `json:"events,omitempty"`
	Handled []string        `json:"handled,omitempty"`
}

func (r workRecord) name() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%q:%q:%t:%q:%d", r.Key, r.Runner, r.Job, r.ID, r.Attempt))))
}

func (r workRecord) route() string {
	prefix := "/runs/"
	if r.Job {
		prefix = "/jobs/"
	}
	return prefix + url.PathEscape(r.ID) + "/"
}

func (s Store) privateWork(name string) string {
	return filepath.Join(s.Home, "runs", "private", "attempt-"+name)
}

func (s Store) workRecords() (string, error) {
	base := filepath.Join(s.Home, "runs")
	if err := privateDir(base); err != nil {
		return "", err
	}
	if err := privateDir(filepath.Join(base, "private")); err != nil {
		return "", err
	}
	dir := filepath.Join(base, "pending")
	return dir, privateDir(dir)
}

type workAttempt struct {
	*link
	record       workRecord
	dir, private string
	guard        *os.File
}

func (d *daemon) beginAttempt(l *link, id string, job bool, attempt, seq int) (*workAttempt, error) {
	if attempt < 1 || seq < 1 || id == "" || id == "." || id == ".." {
		return nil, errors.New("invalid work identity")
	}
	dir, err := d.store.workRecords()
	if err != nil {
		return nil, err
	}
	rec := workRecord{Key: l.Key, Runner: l.RunnerID, ID: id, Job: job, Attempt: attempt, Next: seq}
	name := rec.name()
	w := &workAttempt{link: l, record: rec, dir: filepath.Join(dir, name), private: d.store.privateWork(name)}
	if err = os.Mkdir(w.dir, 0700); err != nil {
		return nil, err
	}
	w.guard, err = takeLock(filepath.Join(w.dir, "active.lock"))
	if err != nil {
		os.Remove(w.dir)
		return nil, err
	}
	if err = writeJSON(filepath.Join(w.dir, "record.json"), rec); err != nil {
		w.guard.Close()
		os.RemoveAll(w.dir)
		return nil, err
	}
	return w, nil
}

func (w *workAttempt) post(ctx context.Context, action string, body fields, out any) error {
	body["attempt"] = w.record.Attempt
	return w.api.post(ctx, w.record.route()+action, body, out)
}

func (w *workAttempt) deliver(ctx context.Context, events any, handled []string, next int) (runState, error) {
	var state runState
	raw, err := json.Marshal(events)
	if err != nil {
		return state, err
	}
	w.record.Next, w.record.Events, w.record.Handled = next, raw, handled
	if err = writeJSON(filepath.Join(w.dir, "record.json"), w.record); err != nil {
		return state, err
	}
	body := fields{"events": w.record.Events}
	if len(handled) > 0 {
		body["handledInputIds"] = handled
	}
	err = retry(ctx, func(c context.Context) error { return w.post(c, "events", body, &state) })
	return state, err
}

func (w *workAttempt) close(d *daemon, err error) {
	if e := w.guard.Close(); e != nil {
		d.log.Warn("could not release attempt record", "error", e)
	}
	var response *apiError
	if err == nil || lostWork(err) || errors.Is(err, errReleased) || errors.As(err, &response) && response.Status == 404 {
		if e := os.RemoveAll(w.dir); e != nil {
			d.log.Warn("could not remove attempt record", "error", e)
		}
	} else {
		d.log.Warn("retaining interrupted attempt for recovery", "error", err)
	}
}

func (w *workAttempt) recover(ctx context.Context) error {
	if err := os.RemoveAll(w.private); err != nil {
		return err
	}
	if w.link == nil {
		return nil
	}
	detail := "The runner restarted; the run it left behind was stopped."
	if w.record.Job {
		detail = "The runner restarted; the job it left behind was stopped."
	}
	var events []json.RawMessage
	if len(w.record.Events) > 0 {
		if err := json.Unmarshal(w.record.Events, &events); err != nil {
			return err
		}
	}
	notice := fields{"seq": w.record.Next, "at": stamp(), "content": detail}
	if w.record.Job {
		notice["type"], notice["stream"] = "log", "runner"
	} else {
		notice["type"], notice["meta"] = "status", fields{"orphaned": true}
	}
	raw, err := json.Marshal(notice)
	if err != nil {
		return err
	}
	events = append(events, raw)
	body := fields{"events": events}
	if len(w.record.Handled) > 0 {
		body["handledInputIds"] = w.record.Handled
	}
	var state runState
	if err = w.post(ctx, "events", body, &state); err != nil {
		return err
	}
	if state.Accepted+state.Duplicates != len(events) {
		return errors.New("incomplete recovery event acknowledgment")
	}
	if state.Cancel {
		return w.post(ctx, "cancelAck", fields{}, nil)
	}
	return w.post(ctx, "fail", fields{"reason": "leaseExpired", "detail": detail}, nil)
}

// Called with the daemon lock held, before the first heartbeat or claim.
func (d *daemon) recoverAttempts(ctx context.Context, links []*link) error {
	base, err := d.store.workRecords()
	if err != nil {
		return err
	}
	dirs, err := os.ReadDir(base)
	if err != nil {
		return err
	}
	for _, entry := range dirs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !entry.IsDir() || len(entry.Name()) != 64 {
			continue
		}
		dir := filepath.Join(base, entry.Name())
		path := filepath.Join(dir, "record.json")
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 16<<20 {
			continue
		}
		var rec workRecord
		if readJSON(path, &rec) != nil || rec.name() != entry.Name() || rec.Attempt < 1 || rec.Next < 1 || rec.ID == "" || rec.ID == "." || rec.ID == ".." || strings.ContainsAny(rec.ID, "/\\") {
			continue
		}
		lock, err := takeLock(filepath.Join(dir, "active.lock"))
		if err != nil {
			if errors.Is(err, errLocked) {
				continue
			}
			return err
		}
		w := workAttempt{record: rec, dir: dir, guard: lock, private: d.store.privateWork(entry.Name())}
		for _, l := range links {
			if l.Key == rec.Key && l.RunnerID == rec.Runner {
				w.link = l
				break
			}
		}
		report, cancel := context.WithTimeout(ctx, 8*time.Second)
		err = w.recover(report)
		cancel()
		w.close(d, err)
	}
	return nil
}
