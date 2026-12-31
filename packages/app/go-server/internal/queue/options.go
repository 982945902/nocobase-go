package queue

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
)

// Backoff specifies the built-in retry strategy. Delay is in milliseconds.
type Backoff struct {
	Type   string  `json:"type"`
	Delay  float64 `json:"delay,omitempty"`
	Jitter float64 `json:"jitter,omitempty"`
}

// Retention limits a memory queue's finished history. Age is in seconds.
type Retention struct {
	Immediate bool   `json:"-"`
	Count     *int64 `json:"count,omitempty"`
	Age       *int64 `json:"age,omitempty"`
}

// ResolvedJobOptions is the validated, fully resolved policy for one publication.
type ResolvedJobOptions struct {
	Priority, Attempts             int64
	Delay                          float64
	Backoff                        *Backoff
	RemoveOnComplete, RemoveOnFail Retention
}

func mergeJobOptions(defaults, overrides JobOptions) (JobOptions, error) {
	if overrides.Attempts < 0 || overrides.Attempts > maxSafeInteger {
		return JobOptions{}, errors.New("queue attempts must be a positive integer")
	}
	if overrides.Attempts != 0 {
		defaults.Attempts = overrides.Attempts
	}
	if overrides.Backoff != nil {
		backoff, err := parseBackoff(overrides.Backoff)
		if err != nil {
			return JobOptions{}, err
		}
		defaults.Backoff = backoff
	}
	for _, field := range []struct {
		name   string
		input  any
		output *any
	}{
		{"removeOnComplete", overrides.RemoveOnComplete, &defaults.RemoveOnComplete}, {"removeOnFail", overrides.RemoveOnFail, &defaults.RemoveOnFail},
	} {
		if field.input == nil {
			continue
		}
		retention, err := parseRetention(field.input, field.name)
		if err != nil {
			return JobOptions{}, err
		}
		*field.output = retention
	}
	if overrides.JobIDProducer != nil {
		defaults.JobIDProducer = overrides.JobIDProducer
	}
	return defaults, nil
}

func parseBackoff(value any) (Backoff, error) {
	var backoff Backoff
	data, err := json.Marshal(value)
	if err != nil {
		return backoff, fmt.Errorf("queue backoff: %w", err)
	}
	if len(data) > 0 && data[0] == '{' {
		var fields struct {
			Type   string          `json:"type"`
			Delay  json.RawMessage `json:"delay"`
			Jitter json.RawMessage `json:"jitter"`
		}
		if err := decodeObject(data, &fields); err != nil {
			return backoff, fmt.Errorf("queue backoff: %w", err)
		}
		backoff.Type = fields.Type
		if backoff.Type != "fixed" && backoff.Type != "exponential" {
			return backoff, errors.New("queue backoff type must be fixed or exponential")
		}
		for _, field := range []struct {
			raw    json.RawMessage
			target *float64
		}{{fields.Delay, &backoff.Delay}, {fields.Jitter, &backoff.Jitter}} {
			if field.raw == nil {
				continue
			}
			if err := json.Unmarshal(field.raw, field.target); err != nil || bytes.Equal(field.raw, []byte("null")) {
				return backoff, errors.New("queue backoff delay and jitter must be numbers")
			}
		}
	} else {
		backoff.Type = "fixed"
		if err := json.Unmarshal(data, &backoff.Delay); err != nil || bytes.Equal(data, []byte("null")) {
			return backoff, errors.New("queue backoff must be milliseconds or {type, delay, jitter}")
		}
	}
	if backoff.Delay < 0 || backoff.Jitter < 0 || backoff.Jitter > 1 {
		return backoff, errors.New("queue backoff requires a non-negative delay and jitter between 0 and 1")
	}
	return backoff, nil
}

func parseRetention(value any, label string) (Retention, error) {
	if policy, ok := value.(Retention); ok && policy.Immediate {
		if policy.Count != nil || policy.Age != nil {
			return Retention{}, fmt.Errorf("queue %s combines immediate removal with retention bounds", label)
		}
		return policy, nil
	}
	var result Retention
	data, err := json.Marshal(value)
	if err != nil {
		return result, fmt.Errorf("queue %s: %w", label, err)
	}
	switch string(data) {
	case "true":
		return Retention{Immediate: true}, nil
	case "false":
		return result, nil
	}
	if len(data) > 0 && data[0] == '{' {
		var fields struct {
			Count json.RawMessage `json:"count"`
			Age   json.RawMessage `json:"age"`
		}
		if err := decodeObject(data, &fields); err != nil {
			return result, fmt.Errorf("queue %s: %w", label, err)
		}
		for _, field := range []struct {
			name   string
			raw    json.RawMessage
			target **int64
		}{{"count", fields.Count, &result.Count}, {"age", fields.Age, &result.Age}} {
			if field.raw == nil {
				continue
			}
			n, err := readInteger(field.raw, label+"."+field.name, false)
			if err != nil {
				return result, err
			}
			*field.target = &n
		}
		return result, nil
	}
	n, err := readInteger(data, label, false)
	if err != nil {
		return result, fmt.Errorf("queue %s must be a boolean, a count or {count, age}: %w", label, err)
	}
	return Retention{Count: &n}, nil
}

func prepareJobs(queue string, entries []PublishEntry, defaults JobOptions, options PublishOptions) ([]PreparedJob, error) {
	if options.Priority < 0 || options.Priority > maxPriority {
		return nil, fmt.Errorf("queue priority must be between 0 and %d", maxPriority)
	}
	if options.Delay < 0 || math.IsNaN(options.Delay) || math.IsInf(options.Delay, 0) {
		return nil, errors.New("queue delay must be a finite, non-negative number")
	}
	merged, err := mergeJobOptions(defaults, options.JobOptions)
	if err != nil {
		return nil, err
	}
	resolved := ResolvedJobOptions{Priority: options.Priority, Delay: options.Delay, Attempts: merged.Attempts,
		RemoveOnComplete: merged.RemoveOnComplete.(Retention), RemoveOnFail: merged.RemoveOnFail.(Retention)}
	if backoff, ok := merged.Backoff.(Backoff); ok {
		resolved.Backoff = &backoff
	}
	jobs := make([]PreparedJob, len(entries))
	for i, entry := range entries {
		if entry.Channel == "" {
			return nil, errors.New("a queue channel must be a non-empty string")
		}
		message, err := json.Marshal(entry.Message)
		if err != nil {
			return nil, fmt.Errorf("queue message must serialize to JSON: %w", err)
		}
		var id string
		if merged.JobIDProducer != nil {
			id = merged.JobIDProducer(queue, entry.Channel, entry.Message)
			if err := validateJobID(id); err != nil {
				return nil, err
			}
		}
		jobs[i] = PreparedJob{JobID: id, Channel: entry.Channel, Text: string(message), Options: resolved}
	}
	return jobs, nil
}

func validateJobID(id string) error {
	if id == "" {
		return errors.New("a queue job ID must be a non-empty string")
	}
	number := id
	if strings.HasPrefix(number, "-") {
		number = number[1:]
	}
	if number != "" && !strings.ContainsFunc(number, func(r rune) bool { return r < '0' || r > '9' }) {
		n, err := strconv.ParseFloat(id, 64)
		if err == nil && math.Abs(n) < 1e21 && strconv.FormatFloat(n, 'f', -1, 64) == id && id != "-0" {
			return fmt.Errorf("queue job ID %q cannot be an integer", id)
		}
	}
	if id == "NaN" {
		return fmt.Errorf("invalid queue job ID %q", id)
	}
	if count := strings.Count(id, ":"); count != 0 && count != 2 {
		return fmt.Errorf("queue job ID %q cannot contain ':'", id)
	}
	return nil
}

func retryDelay(backoff *Backoff, failures int64) float64 {
	if backoff == nil || backoff.Delay == 0 {
		return 0
	}
	delay := backoff.Delay
	if backoff.Type == "exponential" {
		delay = math.Round(math.Ldexp(delay, int(min(failures-1, 1024))))
	}
	if backoff.Jitter > 0 && !math.IsInf(delay, 1) {
		delay = math.Floor(delay * (1 - backoff.Jitter + rand.Float64()*backoff.Jitter))
	}
	return delay
}
