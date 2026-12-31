package queue

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type memoryState struct {
	Version   int        `json:"version"`
	Namespace string     `json:"namespace"`
	Queue     string     `json:"queue"`
	Jobs      []savedJob `json:"jobs"`
}

type savedJob struct {
	ID       string          `json:"jobId"`
	Channel  string          `json:"channel"`
	Message  *string         `json:"message"`
	Priority json.RawMessage `json:"priority"`
	Attempts json.RawMessage `json:"attempts"`
	Backoff  json.RawMessage `json:"backoff,omitempty"`
	Complete json.RawMessage `json:"removeOnComplete"`
	Fail     json.RawMessage `json:"removeOnFail"`
	Started  json.RawMessage `json:"started"`
	Failures json.RawMessage `json:"failures"`
	Due      json.RawMessage `json:"delayedUntil,omitempty"`
}

func memoryStatePath(dir, namespace, queue string) (string, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode([2]string{namespace, queue}); err != nil {
		return "", err
	}
	// JSON.stringify emits these Unicode separators as literal characters.
	identity := strings.NewReplacer(`\\`, `\\`, `\u2028`, "\u2028", `\u2029`, "\u2029").Replace(strings.TrimSuffix(buf.String(), "\n"))
	file := "queue." + base64.RawURLEncoding.EncodeToString([]byte(identity)) + ".state.json"
	if len(file) > 255 {
		return "", fmt.Errorf("queue %q in namespace %q exceeds the 255-byte state filename limit", queue, namespace)
	}
	return filepath.Join(dir, file), nil
}

func readMemoryState(file, namespace, queue string) ([]*memoryJob, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	jobs, err := decodeMemoryState(data, namespace, queue)
	if err != nil {
		return nil, fmt.Errorf("invalid queue state file %s: %w", file, err)
	}
	return jobs, nil
}

func decodeMemoryState(data []byte, namespace, queue string) ([]*memoryJob, error) {
	var saved memoryState
	if err := json.Unmarshal(data, &saved); err != nil {
		return nil, err
	}
	if saved.Version != 1 || saved.Namespace != namespace || saved.Queue != queue || saved.Jobs == nil {
		return nil, errors.New("invalid state version, identity or jobs")
	}
	jobs := make([]*memoryJob, 0, len(saved.Jobs))
	ids := make(map[string]struct{}, len(saved.Jobs))
	for _, row := range saved.Jobs {
		if err := validateJobID(row.ID); err != nil {
			return nil, err
		}
		if _, duplicate := ids[row.ID]; duplicate {
			return nil, fmt.Errorf("duplicate job ID %q", row.ID)
		}
		ids[row.ID] = struct{}{}
		if row.Channel == "" || row.Message == nil || !json.Valid([]byte(*row.Message)) {
			return nil, fmt.Errorf("invalid channel or JSON message for job %q", row.ID)
		}
		job := &memoryJob{PreparedJob: PreparedJob{JobID: row.ID, Channel: row.Channel, Text: *row.Message}}
		for _, field := range []struct {
			name   string
			raw    json.RawMessage
			target *int64
		}{
			{"priority", row.Priority, &job.Options.Priority}, {"attempts", row.Attempts, &job.Options.Attempts}, {"started", row.Started, &job.started}, {"failures", row.Failures, &job.failures}, {"delayedUntil", row.Due, &job.due},
		} {
			if field.name == "delayedUntil" && field.raw == nil {
				continue
			}
			n, err := readInteger(field.raw, field.name, field.name == "attempts")
			if err != nil {
				return nil, err
			}
			*field.target = n
		}
		if job.failures >= job.Options.Attempts || job.failures > job.started {
			return nil, fmt.Errorf("invalid attempt counters for job %q", row.ID)
		}
		if row.Backoff != nil {
			b, err := parseBackoff(row.Backoff)
			if err != nil {
				return nil, err
			}
			job.Options.Backoff = &b
		}
		complete, err := parseRetention(row.Complete, "removeOnComplete")
		if err != nil {
			return nil, err
		}
		fail, err := parseRetention(row.Fail, "removeOnFail")
		if err != nil {
			return nil, err
		}
		job.Options.RemoveOnComplete, job.Options.RemoveOnFail = complete, fail
		jobs = append(jobs, job)
	}
	return jobs, nil
}

type persistedJob struct {
	ID       string   `json:"jobId"`
	Channel  string   `json:"channel"`
	Message  string   `json:"message"`
	Priority int64    `json:"priority"`
	Attempts int64    `json:"attempts"`
	Backoff  *Backoff `json:"backoff,omitempty"`
	Complete any      `json:"removeOnComplete"`
	Fail     any      `json:"removeOnFail"`
	Started  int64    `json:"started"`
	Failures int64    `json:"failures"`
	Due      int64    `json:"delayedUntil,omitempty"`
}

func retentionState(policy Retention) any {
	if policy.Immediate {
		return true
	}
	if policy.Count == nil && policy.Age == nil {
		return false
	}
	return policy
}

func (r *memoryRuntime) snapshot() []persistedJob {
	jobs := make([]*memoryJob, 0, len(r.jobs))
	for _, job := range r.active {
		jobs = append(jobs, job)
	}
	slices.SortFunc(jobs, func(a, b *memoryJob) int { return cmp.Compare(a.sequence, b.sequence) })
	start := len(jobs)
	jobs = append(jobs, r.waiting.jobs...)
	slices.SortFunc(jobs[start:], func(a, b *memoryJob) int {
		if order := cmp.Compare(a.Options.Priority, b.Options.Priority); order != 0 {
			return order
		}
		return cmp.Compare(a.sequence, b.sequence)
	})
	start = len(jobs)
	jobs = append(jobs, r.delayed.jobs...)
	slices.SortFunc(jobs[start:], func(a, b *memoryJob) int {
		if order := cmp.Compare(a.due, b.due); order != 0 {
			return order
		}
		return cmp.Compare(a.sequence, b.sequence)
	})
	rows := make([]persistedJob, 0, len(jobs))
	for _, job := range jobs {
		rows = append(rows, persistedJob{ID: job.JobID, Channel: job.Channel, Message: job.Text, Priority: job.Options.Priority, Attempts: job.Options.Attempts,
			Backoff: job.Options.Backoff, Complete: retentionState(job.Options.RemoveOnComplete), Fail: retentionState(job.Options.RemoveOnFail), Started: job.started, Failures: job.failures, Due: job.due})
	}
	return rows
}

func writeMemoryState(file, namespace, queue string, jobs []persistedJob) error {
	state := struct {
		Version   int            `json:"version"`
		Namespace string         `json:"namespace"`
		Queue     string         `json:"queue"`
		Jobs      []persistedJob `json:"jobs"`
	}{1, namespace, queue, jobs}
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		return err
	}
	// A short temporary basename leaves room for the longest valid state filename.
	tmp, err := os.CreateTemp(filepath.Dir(file), ".queue-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	enc := json.NewEncoder(tmp)
	enc.SetIndent("", "  ")
	encodeErr := enc.Encode(state)
	var syncErr error
	if encodeErr == nil {
		syncErr = tmp.Sync()
	}
	if err := errors.Join(encodeErr, syncErr, tmp.Close()); err != nil {
		return fmt.Errorf("write queue state %s: %w", file, err)
	}
	if err := os.Rename(tmp.Name(), file); err != nil {
		return fmt.Errorf("replace queue state %s: %w", file, err)
	}
	return nil
}
