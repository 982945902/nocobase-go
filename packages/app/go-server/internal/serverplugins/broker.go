package serverplugins

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"nocobase.local/server/internal/tsroutes"
)

const brokerExample = "@nocobase/app-plugin-message-broker-example"

var brokerName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]*$`)

type brokerBackend struct {
	Adapter       string
	Publishers    map[string]struct{ Topic string }
	Subscriptions map[string]struct {
		Topic                   string
		MaxAttempts, RetryDelay *int
		Concurrency             brokerOption[int]
		Ordered                 brokerOption[bool]
	}
}

// An omitted option uses its default. Explicit null is invalid in the
// upstream inMemory binding, as are mismatched JSON types.
type brokerOption[T int | bool] struct{ value *T }

func (o *brokerOption[T]) UnmarshalJSON(data []byte) error {
	if err := json.Unmarshal(data, &o.value); err != nil {
		return err
	}
	if o.value == nil {
		return errors.New("broker subscription option cannot be null")
	}
	return nil
}

type brokerGrant struct {
	Publishers    []string `json:"publishers"`
	Subscriptions []string `json:"subscriptions"`
}

var exampleBrokerGrant = brokerGrant{
	Publishers:    []string{"orderEvents"},
	Subscriptions: []string{"orderShipments", "customerOrderStats", "paymentEvents"},
}

type BrokerPlan struct {
	PublisherTopics map[string]string
	bindings        map[string]*tsroutes.BrokerBinding
}

func PrepareBroker(dir string, raw, permissions any) (*BrokerPlan, error) {
	names, err := extensions(dir)
	if err != nil {
		return nil, err
	}
	grants := make(map[string]brokerGrant)
	if permissions != nil {
		data, err := json.Marshal(permissions)
		if err != nil {
			return nil, err
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&grants); err != nil {
			return nil, fmt.Errorf("pluginBrokerGrants: %w", err)
		}
		for owner, grant := range grants {
			if !slices.Contains(names, owner) || owner == brokerExample || owner == tsroutes.BrokerPlugin || len(grant.Publishers)+len(grant.Subscriptions) == 0 {
				return nil, fmt.Errorf("invalid pluginBrokerGrants for %q", owner)
			}
		}
	}
	if slices.Contains(names, brokerExample) {
		grants[brokerExample] = exampleBrokerGrant
	}
	plan := &BrokerPlan{}
	if len(grants) == 0 {
		return plan, nil
	}
	var config struct {
		Default  string
		Backends map[string]brokerBackend
	}
	var backend brokerBackend
	if raw != nil {
		data, err := json.Marshal(raw)
		if err != nil {
			return nil, err
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&config); err != nil {
			return nil, fmt.Errorf("messageBroker: %w", err)
		}
		backend = config.Backends[config.Default]
		if !brokerName.MatchString(config.Default) || len(config.Backends) != 1 || backend.Adapter != "inMemory" {
			return nil, errors.New("plugin broker requires one configured inMemory backend")
		}
	}
	plan.PublisherTopics = make(map[string]string)
	plan.bindings = make(map[string]*tsroutes.BrokerBinding, len(grants))
	consumers := make(map[string]string)
	for _, owner := range names {
		grant, ok := grants[owner]
		if !ok {
			continue
		}
		binding, err := backend.bind(grant)
		if err != nil {
			return nil, fmt.Errorf("broker binding for %s: %w", owner, err)
		}
		for _, name := range grant.Subscriptions {
			if other := consumers[name]; other != "" {
				return nil, fmt.Errorf("subscription %q already granted to %s", name, other)
			}
			consumers[name] = owner
		}
		for _, name := range grant.Publishers {
			if topic := backend.Publishers[name].Topic; topic != "" {
				plan.PublisherTopics[name] = topic
			}
		}
		plan.bindings[owner] = binding
	}
	return plan, nil
}

func (backend brokerBackend) bind(grant brokerGrant) (*tsroutes.BrokerBinding, error) {
	binding := &tsroutes.BrokerBinding{Publishers: map[string]bool{}, Subscriptions: map[string]tsroutes.Subscription{}}
	for _, name := range grant.Publishers {
		topic := backend.Publishers[name].Topic
		if !brokerName.MatchString(name) || binding.Publishers[name] || topic != "" && !brokerName.MatchString(topic) {
			return nil, fmt.Errorf("invalid publisher binding %q", name)
		}
		binding.Publishers[name] = true
	}
	for _, name := range grant.Subscriptions {
		if !brokerName.MatchString(name) || binding.Subscriptions[name].Topic != "" {
			return nil, fmt.Errorf("invalid subscription binding %q", name)
		}
		options := backend.Subscriptions[name]
		if options.Topic == "" {
			options.Topic = name
		}
		if !brokerName.MatchString(options.Topic) {
			return nil, fmt.Errorf("invalid subscription topic for %s", name)
		}
		sub := tsroutes.Subscription{Topic: options.Topic, MaxAttempts: 3, Concurrency: 1}
		if options.Ordered.value != nil {
			sub.Ordered = *options.Ordered.value
		}
		if options.MaxAttempts != nil {
			sub.MaxAttempts = *options.MaxAttempts
		}
		if sub.MaxAttempts <= 0 {
			return nil, fmt.Errorf("invalid maxAttempts for %s", name)
		}
		if options.Concurrency.value != nil {
			sub.Concurrency = *options.Concurrency.value
		}
		if sub.Concurrency <= 0 {
			return nil, fmt.Errorf("invalid concurrency for %s", name)
		}
		if options.RetryDelay != nil {
			if *options.RetryDelay < 0 || int64(*options.RetryDelay) > int64((1<<63-1)/time.Millisecond) {
				return nil, fmt.Errorf("invalid retryDelay for %s", name)
			}
			sub.RetryDelay = time.Duration(*options.RetryDelay) * time.Millisecond
		}
		binding.Subscriptions[name] = sub
	}
	return binding, nil
}

// CallService is a trusted Go entry point. The token is the plugin's named server export.
func (s *Runtime) CallService(ctx context.Context, owner string, tx *sql.Tx, token, method string, args ...any) (json.RawMessage, error) {
	s.servicesMu.RLock()
	defer s.servicesMu.RUnlock()
	for _, p := range s.services {
		if p.Owner() == owner {
			return p.CallService(ctx, tx, token, method, args...)
		}
	}
	return nil, fmt.Errorf("service provider %q is not registered", owner)
}
