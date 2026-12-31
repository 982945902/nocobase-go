// Package audit collects route events for application-scoped destinations.
package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"sync"
	"time"
)

const ServiceToken = "@nocobase/audit"

const (
	deliveryTimeout = time.Second
	maxPending      = 64
)

type Translation struct {
	Namespace string `json:"ns"`
	Key       string `json:"key"`
}

type Actor struct {
	Type     string `json:"type"`
	UserID   string `json:"userId,omitempty"`
	APIKeyID string `json:"apiKeyId,omitempty"`
	RunID    string `json:"runId,omitempty"`
}

type Target struct {
	Collection string `json:"collection"`
	Key        any    `json:"key,omitempty"`
}

type Event struct {
	RequestID         string       `json:"requestId"`
	Resource          string       `json:"resource"`
	Action            string       `json:"action"`
	OperationName     string       `json:"operationName"`
	OperationNameI18n *Translation `json:"operationNameI18n,omitempty"`
	Source            *Target      `json:"source,omitempty"`
	Targets           []Target     `json:"targets"`
	Actor             Actor        `json:"actor"`
	Roles             []string     `json:"roles"`
	IP                string       `json:"ip,omitempty"`
	UserAgent         string       `json:"userAgent,omitempty"`
	Outcome           string       `json:"outcome"`
	Status            int          `json:"status"`
	DurationMS        int64        `json:"durationMs"`
	OccurredAt        string       `json:"occurredAt"`
	Request           any          `json:"request,omitempty"`
	Response          any          `json:"response,omitempty"`
	Metadata          any          `json:"metadata,omitempty"`
}

// Receiver consumes an event and honors the delivery context's cancellation.
type Receiver interface {
	Write(context.Context, Event) error
}

type ReceiverFunc func(context.Context, Event) error

func (f ReceiverFunc) Write(ctx context.Context, event Event) error { return f(ctx, event) }

type TransportContext struct {
	Name       string
	StorageDir string
	Report     func(message string)
}

type Driver struct {
	Name            string
	CreateTransport func(map[string]any, TransportContext) (Receiver, error)
}

type Destination struct {
	Driver  string         `json:"driver"`
	Options map[string]any `json:"options,omitempty"`
}

type Config struct {
	Enabled       *bool                  `json:"enabled,omitempty"`
	AutoDetect    bool                   `json:"autoDetect,omitempty"`
	CaptureBody   *bool                  `json:"captureBody,omitempty"`
	Redact        RedactRules            `json:"redact,omitempty"`
	RetentionDays int                    `json:"retentionDays,omitempty"`
	Transports    map[string]Destination `json:"transports,omitempty"`
}

type ActorResolver func(*http.Request) (Actor, bool)
type Reporter func(message, destination string)

type Registration interface {
	RegisterDriver(Driver) error
	RegisterActorResolver(ActorResolver)
}

type destination struct {
	name     string
	receiver Receiver
	pending  chan struct{}
	writes   sync.WaitGroup
}

// Service owns the drivers and receiver lifecycle for one application.
type Service struct {
	mu              sync.RWMutex
	drivers         map[string]Driver
	actors          []ActorResolver
	destinations    []*destination
	config          Config
	started, closed bool
	lifetime        context.Context
	cancel          context.CancelFunc
	report          Reporter
}

var auditName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)

func New(report Reporter) *Service {
	ctx, cancel := context.WithCancel(context.Background())
	file := fileDriver()
	return &Service{drivers: map[string]Driver{file.Name: file}, lifetime: ctx, cancel: cancel, report: report}
}

func (s *Service) RegisterDriver(driver Driver) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started || s.closed {
		return errors.New("register audit drivers before routes are installed")
	}
	if !auditName.MatchString(driver.Name) || driver.CreateTransport == nil {
		return errors.New("an audit driver requires a valid name and a factory")
	}
	if _, exists := s.drivers[driver.Name]; exists {
		return fmt.Errorf("audit driver %q is already registered", driver.Name)
	}
	s.drivers[driver.Name] = driver
	return nil
}

func (s *Service) RegisterActorResolver(resolve ActorResolver) {
	if resolve == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Copy on registration so requests can iterate a stable slice without a lock.
	s.actors = append(slices.Clone(s.actors), resolve)
}

func (s *Service) Start(config Config, storageDir string) error {
	s.mu.Lock()
	if s.started || s.closed {
		s.mu.Unlock()
		return errors.New("audit service has already been started or closed")
	}
	s.started = true
	drivers := s.drivers
	s.mu.Unlock()
	if err := config.Redact.validate(); err != nil {
		return err
	}
	if config.RetentionDays != 0 && (config.RetentionDays < 7 || config.RetentionDays > 3650) {
		return errors.New("audit retentionDays must be an integer between 7 and 3650")
	}
	for name, definition := range config.Transports {
		if !auditName.MatchString(name) || !auditName.MatchString(definition.Driver) {
			return errors.New("invalid audit destination or driver name")
		}
	}
	if config.Enabled != nil && !*config.Enabled {
		return nil
	}
	for name, definition := range config.Transports {
		if _, exists := drivers[definition.Driver]; !exists {
			return fmt.Errorf("audit destination %q uses unregistered driver %q", name, definition.Driver)
		}
	}
	var opened []*destination
	for name, definition := range config.Transports {
		options := maps.Clone(definition.Options)
		if options == nil {
			options = make(map[string]any)
		}
		if _, set := options["retentionDays"]; definition.Driver == "file" && !set && config.RetentionDays != 0 {
			options["retentionDays"] = config.RetentionDays
		}
		receiver, err := drivers[definition.Driver].CreateTransport(options, TransportContext{
			Name: name, StorageDir: storageDir, Report: func(message string) { s.reportProblem(message, name) },
		})
		if err != nil || receiver == nil {
			s.closeDestinations(opened)
			return fmt.Errorf("invalid configuration for audit destination %q (driver %q)", name, definition.Driver)
		}
		opened = append(opened, &destination{name: name, receiver: receiver, pending: make(chan struct{}, maxPending)})
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.closeDestinations(opened)
		return errors.New("audit service was closed during startup")
	}
	config.Redact = mergeRules(config.Redact)
	if config.CaptureBody != nil {
		value := *config.CaptureBody
		config.CaptureBody = &value
	}
	s.config = config
	s.destinations = opened
	s.mu.Unlock()
	return nil
}

func (s *Service) activeConfig() (Config, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.config, len(s.destinations) != 0
}

func (s *Service) resolveActor(r *http.Request, fallback Actor) Actor {
	if fallback.Type == "agentRun" {
		return fallback
	}
	s.mu.RLock()
	resolvers := s.actors
	s.mu.RUnlock()
	for _, resolve := range resolvers {
		if actor, ok := resolve(r); ok {
			return actor
		}
	}
	if fallback.Type == "" {
		return Actor{Type: "anonymous"}
	}
	return fallback
}

// Record delivers an already sanitized event. Each destination receives its own event copy.
func (s *Service) Record(event Event) {
	s.mu.RLock()
	destinations := s.destinations
	if len(destinations) == 0 {
		s.mu.RUnlock()
		return
	}
	payload, err := json.Marshal(event)
	if err != nil {
		s.mu.RUnlock()
		s.reportProblem("Could not collect audit event.", "")
		return
	}
	ctx, cancel := context.WithTimeout(s.lifetime, deliveryTimeout)
	defer cancel()
	var admitted []<-chan struct{}
	var dropped []string
	for _, entry := range destinations {
		select {
		case entry.pending <- struct{}{}:
			entry.writes.Add(1)
			done := make(chan struct{})
			admitted = append(admitted, done)
			go s.deliver(ctx, entry, payload, done)
		default:
			dropped = append(dropped, entry.name)
		}
	}
	s.mu.RUnlock()
	for _, name := range dropped {
		s.reportProblem("Audit destination has too many pending writes; events were dropped.", name)
	}
	for _, done := range admitted {
		select {
		case <-done:
		case <-ctx.Done():
			return
		}
	}
}

func (s *Service) deliver(ctx context.Context, entry *destination, payload []byte, done chan struct{}) {
	defer entry.writes.Done()
	defer func() { <-entry.pending; close(done) }()
	defer func() {
		if recover() != nil {
			s.reportProblem("Could not write audit event.", entry.name)
		}
	}()
	var event Event
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	if decoder.Decode(&event) != nil || entry.receiver.Write(ctx, event) != nil {
		s.reportProblem("Could not write audit event.", entry.name)
	}
}

func (s *Service) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	opened := s.destinations
	s.destinations = nil
	s.cancel()
	s.mu.Unlock()
	s.closeDestinations(opened)
}

func (s *Service) closeDestinations(opened []*destination) {
	var closed sync.WaitGroup
	for _, entry := range opened {
		closed.Go(func() {
			s.awaitShutdown(entry.name, "Audit writes did not settle during shutdown.", entry.writes.Wait)
			if closer, ok := entry.receiver.(interface{ Close() error }); ok {
				s.awaitShutdown(entry.name, "Audit destination shutdown timed out.", func() {
					if closer.Close() != nil {
						s.reportProblem("Could not close audit destination.", entry.name)
					}
				})
			}
		})
	}
	closed.Wait()
}

func (s *Service) awaitShutdown(name, message string, fn func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if recover() != nil {
				s.reportProblem("Could not close audit destination.", name)
			}
		}()
		fn()
	}()
	timer := time.NewTimer(deliveryTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		s.reportProblem(message, name)
	}
}

func (s *Service) reportProblem(message, name string) {
	if s.report != nil {
		s.report(message, name)
	}
}
