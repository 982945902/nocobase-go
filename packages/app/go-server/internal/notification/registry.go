package notification

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
)

// Channel is one named, independently configured transport instance.
type Channel struct {
	Name    string         `json:"name"`
	Type    string         `json:"type"`
	Enabled bool           `json:"enabled"`
	Config  map[string]any `json:"config"`
}

type Delivery struct {
	ID, NotificationID, Kind, SourceType, SourceID, IdempotencyKey string
	Channel                                                        Channel
	Message, Context                                               map[string]any
	Recipient                                                      any
}

type Transport interface {
	Send(context.Context, Delivery) error
}

type TransportFunc func(context.Context, Delivery) error

func (f TransportFunc) Send(ctx context.Context, d Delivery) error { return f(ctx, d) }

// DeliveryError carries a public, credential-free provider failure.
type DeliveryError struct {
	Code      string `json:"code,omitempty"`
	Category  string `json:"category,omitempty"`
	Message   string `json:"message"`
	Retryable bool   `json:"-"`
	Unknown   bool   `json:"-"`
}

func (e *DeliveryError) Error() string { return e.Message }

type Kind struct {
	ID, Contributor, CategoryKey string
	Name, Category, Trigger      any
	ContributorLabel, Recipients any
	BusinessRule, LanguagePolicy any
	Locales                      []string
	LocaleMode                   string
	PolicyOrder                  []string
	Channels                     map[string]string                       // required, on, off, sender
	ConfiguredSenderChannels     bool                                    // derives sender policies from enabled channels
	Templates                    map[string]map[string]map[string]string // channel type, locale, field
	Variables                    map[string]any                          // preview values
	VariableMetadata             []map[string]any
	ChannelSelection             string
	TemplateByChannel            bool
	Template                     func(context.Context, TemplateRequest) (TemplateResult, error) `json:"-"`
}

type TemplateRequest struct {
	ID          string             `json:"id"`
	Locale      string             `json:"locale"`
	ChannelType string             `json:"channelType,omitempty"`
	Draft       *map[string]string `json:"draft,omitempty"`
	Overrides   *map[string]string `json:"overrides,omitempty"`
	Revision    int                `json:"revision"`
	Actor       string             `json:"actor,omitempty"`
}

type TemplateResult struct {
	Status  string
	Preview map[string]any
}

type localizedText struct {
	Namespace    string `json:"ns"`
	Key          string `json:"key"`
	DefaultValue string `json:"defaultValue"`
}

const ProvidersPlugin = "@nocobase/app-plugin-notification-providers"
const InboxPlugin = "@nocobase/app-plugin-notification-in-app"

func (s *Service) RegisterInbox(transport Transport) error {
	return s.registry.Register("in-app", transport)
}

func (s *Service) RegisterWebPush(transport Transport) error {
	return s.registry.Register("web-push", transport)
}

type ChannelDefinition struct {
	Type, MessageType, Contributor string
	Label                          localizedText
	Fields                         []map[string]any
	Legacy                         bool
}

type ProviderChannels interface {
	ChannelSummary(context.Context, map[string]any) ([]map[string]any, error)
	DiagnoseSMS(context.Context, bool, map[string]bool) ([]SMSIssue, error)
	ComposeSMS(context.Context, string, string, any) (map[string]any, error)
}

type SMSIssue struct {
	Message    localizedText
	BlocksTest bool
}

type smsDirectory func(context.Context, []string, map[string]bool) (map[string][]any, error)

func (s *Service) RegisterSMSDirectory(lookup smsDirectory) (func(), error) {
	r := s.registry
	r.mu.Lock()
	defer r.mu.Unlock()
	if lookup == nil || r.directory != nil {
		return nil, errors.New("invalid or duplicate SMS directory")
	}
	r.directory = lookup
	return sync.OnceFunc(func() { r.mu.Lock(); r.directory = nil; r.mu.Unlock() }), nil
}

func (r *Registry) smsDirectory() smsDirectory {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.directory
}

func (s *Service) RegisterProviderChannels(channels []ChannelDefinition, providers ProviderChannels) error {
	r := s.registry
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.providerMetadata != nil || s.options.ProviderTransport == nil || len(channels) == 0 || providers == nil {
		return errors.New("notification providers require a host transport and channel definitions")
	}
	metadata := make(map[string]map[string]any, len(channels))
	for _, c := range channels {
		if c.Contributor != ProvidersPlugin || c.Label.Namespace != ProvidersPlugin || c.Type == "" || c.MessageType == "" || r.transports[c.Type] != nil || metadata[c.Type] != nil {
			return fmt.Errorf("invalid or duplicate notification channel type %q", c.Type)
		}
		metadata[c.Type] = map[string]any{"typeLabel": c.Label, "channelType": c.MessageType, "fields": c.Fields, "contributor": c.Contributor, "addable": !c.Legacy && len(c.Fields) > 0, "reachesUsers": c.MessageType == "email" || c.Type == "sms"}
	}
	for _, c := range channels {
		r.transports[c.Type] = s.options.ProviderTransport
		r.types = append(r.types, c.Type)
	}
	r.providerMetadata = metadata
	s.providers = providers
	return nil
}

type Registry struct {
	directory        smsDirectory
	providerMetadata map[string]map[string]any
	mu               sync.RWMutex
	transports       map[string]Transport
	types            []string
	kinds            map[string]Kind
	kindOrder        []string
}

func NewRegistry() *Registry {
	return &Registry{transports: make(map[string]Transport), kinds: make(map[string]Kind)}
}

func (r *Registry) Register(typeID string, transport Transport) error {
	if typeID == "" || transport == nil {
		return errors.New("notification transport requires type and implementation")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.transports[typeID]; exists {
		return fmt.Errorf("notification transport %q already registered", typeID)
	}
	r.transports[typeID] = transport
	r.types = append(r.types, typeID)
	return nil
}

func (r *Registry) RegisterKind(kind Kind) error {
	if kind.ID == "" || len(kind.ID) > 200 || kind.Name == nil || kind.Category == nil || kind.CategoryKey == "" || (len(kind.Channels) == 0 && !kind.ConfiguredSenderChannels) {
		return errors.New("incomplete notification kind")
	}
	for _, policy := range kind.Channels {
		if policy != "on" && policy != "off" && policy != "required" && policy != "sender" {
			return errors.New("invalid notification preference policy")
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.kinds[kind.ID]; exists {
		return fmt.Errorf("notification kind %q already registered", kind.ID)
	}
	r.kinds[kind.ID] = kind
	r.kindOrder = append(r.kindOrder, kind.ID)
	return nil
}

func (s *Service) RegisterPluginKind(kind Kind) (func(), error) {
	r := s.registry
	if err := r.RegisterKind(kind); err != nil {
		return nil, err
	}
	return sync.OnceFunc(func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.kinds, kind.ID)
		i := slices.Index(r.kindOrder, kind.ID)
		r.kindOrder = slices.Delete(r.kindOrder, i, i+1)
	}), nil
}

func (r *Registry) transport(typeID string) Transport {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.transports[typeID]
}
func (r *Registry) kind(id string) (Kind, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	k, ok := r.kinds[id]
	return k, ok
}
func (r *Registry) allKinds() []Kind {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Kind, 0, len(r.kinds))
	for _, id := range r.kindOrder {
		out = append(out, r.kinds[id])
	}
	return out
}
func (r *Registry) allTypes() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]string(nil), r.types...)
}

func (r *Registry) metadata(typeID string) map[string]any {
	metadata := map[string]any{"type": typeID, "channelType": typeID, "addable": true}
	r.mu.RLock()
	transport, values := r.transports[typeID], r.providerMetadata[typeID]
	r.mu.RUnlock()
	for key, value := range values {
		metadata[key] = value
	}
	if t, ok := transport.(interface{ Metadata(string) map[string]any }); ok {
		for key, value := range t.Metadata(typeID) {
			metadata[key] = value
		}
	}
	return metadata
}
func (r *Registry) family(typeID string) string {
	family, _ := r.metadata(typeID)["channelType"].(string)
	if family == "" {
		return typeID
	}
	return family
}
