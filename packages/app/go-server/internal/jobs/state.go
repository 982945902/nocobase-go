package jobs

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
)

const (
	maxSafeInteger = 1<<53 - 1
	maxDateMillis  = 8640000000000000
)

type memoryConfig struct {
	backend, scope, namespace, storagePath string
	concurrency, attempts                  int
}

type pendingJob struct {
	JobID      string          `json:"jobId"`
	JobName    string          `json:"jobName"`
	Payload    json.RawMessage `json:"payload"`
	EnqueuedAt int64           `json:"enqueuedAt"`
	Attempts   int64           `json:"attempts"`
	Started    int64           `json:"started"`
	Failures   int64           `json:"failures"`
	sequence   uint64
}

func (cfg memoryConfig) filePath() string {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	// Encoding two strings to a buffer cannot fail.
	_ = encoder.Encode([2]string{cfg.namespace, cfg.scope})
	identity := encoded.Bytes()[:encoded.Len()-1]
	// JSON.stringify leaves these two Unicode separators unescaped.
	if strings.ContainsAny(cfg.namespace, "\u2028\u2029") {
		var buffer bytes.Buffer
		for len(identity) > 0 {
			n := bytes.IndexByte(identity, '\\')
			if n < 0 {
				buffer.Write(identity)
				break
			}
			buffer.Write(identity[:n])
			identity = identity[n:]
			switch {
			case bytes.HasPrefix(identity, []byte(`\u2028`)):
				buffer.WriteRune('\u2028')
				identity = identity[6:]
			case bytes.HasPrefix(identity, []byte(`\u2029`)):
				buffer.WriteRune('\u2029')
				identity = identity[6:]
			default:
				buffer.Write(identity[:2])
				identity = identity[2:]
			}
		}
		identity = buffer.Bytes()
	}
	return filepath.Join(cfg.storagePath, "jobs."+base64.RawURLEncoding.EncodeToString(identity)+".state.json")
}

type stateFile[Job any] struct {
	Version   int    `json:"version"`
	Namespace string `json:"namespace"`
	Scope     string `json:"scope"`
	Jobs      []Job  `json:"jobs"`
}

func (cfg memoryConfig) readState() ([]*pendingJob, error) {
	path := cfg.filePath()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var state stateFile[json.RawMessage]
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("invalid job state file %s: %w", path, err)
	}
	if state.Version != 1 || state.Namespace != cfg.namespace || state.Scope != cfg.scope || state.Jobs == nil {
		return nil, fmt.Errorf("invalid job state file %s: invalid version, identity or jobs", path)
	}
	pending := make([]*pendingJob, 0, len(state.Jobs))
	ids := make(map[string]struct{}, len(state.Jobs))
	for i, raw := range state.Jobs {
		job, err := decodePendingJob(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid job state file %s: jobs[%d]: %w", path, i, err)
		}
		if _, exists := ids[job.JobID]; exists {
			return nil, fmt.Errorf("invalid job state file %s: duplicate job ID %q", path, job.JobID)
		}
		ids[job.JobID] = struct{}{}
		pending = append(pending, job)
	}
	return pending, nil
}

func decodePendingJob(raw json.RawMessage) (*pendingJob, error) {
	var state struct {
		JobID      string          `json:"jobId"`
		JobName    string          `json:"jobName"`
		Payload    json.RawMessage `json:"payload"`
		EnqueuedAt *float64        `json:"enqueuedAt"`
		Attempts   *float64        `json:"attempts"`
		Started    *float64        `json:"started"`
		Failures   *float64        `json:"failures"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, err
	}
	if state.JobID == "" || !validJobName(state.JobName) || state.Payload == nil ||
		!isInteger(state.EnqueuedAt, 0, maxDateMillis) || !isInteger(state.Attempts, 1, maxSafeInteger) ||
		!isInteger(state.Started, 0, maxSafeInteger) || !isInteger(state.Failures, 0, maxSafeInteger) ||
		*state.Failures >= *state.Attempts || *state.Failures > *state.Started {
		return nil, errors.New("invalid pending job metadata")
	}
	return &pendingJob{
		JobID: state.JobID, JobName: state.JobName, Payload: state.Payload,
		EnqueuedAt: int64(*state.EnqueuedAt), Attempts: int64(*state.Attempts),
		Started: int64(*state.Started), Failures: int64(*state.Failures),
	}, nil
}

func isInteger(value *float64, min, max float64) bool {
	return value != nil && *value >= min && *value <= max && *value == math.Trunc(*value)
}

func (cfg memoryConfig) writeState(pending []*pendingJob) error {
	path := cfg.filePath()
	if err := cfg.replaceState(path, pending); err != nil {
		return fmt.Errorf("failed to write job state file %s: %w", path, err)
	}
	return nil
}

func (cfg memoryConfig) replaceState(path string, pending []*pendingJob) error {
	if err := os.MkdirAll(cfg.storagePath, 0o755); err != nil {
		return err
	}
	file, err := os.CreateTemp(cfg.storagePath, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	temporary := file.Name()
	defer func() {
		if temporary != "" {
			_ = os.Remove(temporary)
		}
	}()
	if pending == nil {
		pending = []*pendingJob{}
	}
	state := stateFile[*pendingJob]{Version: 1, Namespace: cfg.namespace, Scope: cfg.scope, Jobs: pending}
	encoder := json.NewEncoder(file)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err = encoder.Encode(state); err == nil {
		err = file.Sync()
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		return err
	}
	temporary = ""
	return nil
}
