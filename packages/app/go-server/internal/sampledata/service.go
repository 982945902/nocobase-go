// Package sampledata runs samples that are built through application services.
package sampledata

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	RecordPrefix = "sample-data:"
	Executed     = "executed"
	Skipped      = "skipped"
)

func RecordName(name string) string { return RecordPrefix + name }

type Registration struct {
	Name        string
	PackageName string
	Run         func(context.Context) error
}

type Record struct {
	Name   string
	Status string
}

type Entry struct {
	Name        string
	PackageName string
	DurationMs  int64
}

// Store is scoped to a call to Ledger.WithSamples.
type Store interface {
	History(context.Context) ([]Record, error)
	RecordExecuted(context.Context, Entry) error
}

// Ledger serializes writable sample runs with other writers to the seed history.
// A read-only run must leave the database unchanged.
type Ledger interface {
	WithSamples(ctx context.Context, writable bool, run func(context.Context, Store) error) error
}

type State struct {
	Ledger  Ledger
	Enabled bool
}

type Failure struct {
	Name  string `json:"name"`
	Error error  `json:"-"`
}

type RunResult struct {
	Executed []string  `json:"executed"`
	Skipped  []string  `json:"skipped"`
	Failed   []Failure `json:"failed"`
}

type Service struct {
	mu            sync.Mutex
	registrations []Registration
	names         map[string]struct{}
	state         State
	rerun         bool
}

func New() *Service { return &Service{} }

func (s *Service) Register(registration Registration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.names[registration.Name]; exists {
		return fmt.Errorf("Sample data %q is already registered.", registration.Name)
	}
	if strings.TrimSpace(registration.Name) == "" || strings.TrimSpace(registration.PackageName) == "" || registration.Run == nil {
		return fmt.Errorf("sample data %q requires a name, package name and run function", registration.Name)
	}
	if s.names == nil {
		s.names = make(map[string]struct{})
	}
	s.names[registration.Name] = struct{}{}
	s.registrations = append(s.registrations, registration)
	return nil
}

func (s *Service) Registrations() []Registration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Registration{}, s.registrations...)
}

func (s *Service) Prepare(state State) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = state
}

func (s *Service) RerunSkipped() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rerun = true
}

func (s *Service) Run(ctx context.Context) (RunResult, error) {
	result := RunResult{Executed: []string{}, Skipped: []string{}, Failed: []Failure{}}
	s.mu.Lock()
	state, registrations := s.state, s.registrations
	if state.Ledger == nil || len(registrations) == 0 {
		s.mu.Unlock()
		return result, nil
	}
	shouldRun := state.Enabled || s.rerun
	s.rerun = false
	s.mu.Unlock()

	err := state.Ledger.WithSamples(ctx, shouldRun, func(ctx context.Context, store Store) error {
		history, err := store.History(ctx)
		if err != nil {
			return err
		}
		executed := make(map[string]struct{}, len(history))
		for _, row := range history {
			if row.Status == Executed {
				executed[row.Name] = struct{}{}
			}
		}
		for _, registration := range registrations {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := RecordName(registration.Name)
			if _, exists := executed[name]; exists {
				continue
			}
			if !shouldRun {
				result.Skipped = append(result.Skipped, registration.Name)
				continue
			}
			started := time.Now()
			if err := registration.Run(ctx); err != nil {
				result.Failed = append(result.Failed, Failure{Name: registration.Name, Error: err})
				continue
			}
			if err := store.RecordExecuted(ctx, Entry{
				Name: name, PackageName: registration.PackageName, DurationMs: time.Since(started).Milliseconds(),
			}); err != nil {
				return fmt.Errorf("record sample data %q: %w", registration.Name, err)
			}
			result.Executed = append(result.Executed, registration.Name)
		}
		return ctx.Err()
	})
	return result, err
}
