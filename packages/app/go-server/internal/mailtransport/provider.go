package mailtransport

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
)

// Provider describes a host-registered mail adapter. Invoke receives a scoped
// account and writes the decoded successful result to output when it is non-nil.
type Provider struct {
	Type, Label  string
	Capabilities map[string]bool
	Invoke       func(ctx context.Context, method string, account Account, input any, output any) error
}

type ProviderError struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Category  string `json:"category"`
	Retryable bool   `json:"retryable"`
}

func (e *ProviderError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return e.Code
}

func (e *ProviderError) Is(target error) bool {
	switch e.Code {
	case "MAIL_PROVIDER_OPERATION_UNSUPPORTED":
		return target == ErrUnsupported
	case "MAIL_EXAMPLE_ATTACHMENT_NOT_FOUND", "MAIL_EXAMPLE_MESSAGE_NOT_FOUND":
		return target == ErrNotFound
	default:
		return false
	}
}

// Registry holds the providers registered with one host. Its zero value is ready to use.
type Registry struct {
	mu        sync.RWMutex
	providers map[string]Provider
	order     []string
}

func (r *Registry) Register(provider Provider) (release func(), err error) {
	if r == nil {
		return nil, errors.New("mail provider registry is unavailable")
	}
	if provider.Type == "" || provider.Type != strings.TrimSpace(provider.Type) || provider.Invoke == nil {
		return nil, errors.New("invalid mail provider registration")
	}
	switch strings.ToLower(provider.Type) {
	case "gmail", "microsoft", "imap-smtp":
		return nil, fmt.Errorf("mail provider type %q is reserved", provider.Type)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.providers[provider.Type]; exists {
		return nil, fmt.Errorf("mail provider type %q is already registered", provider.Type)
	}
	if r.providers == nil {
		r.providers = make(map[string]Provider)
	}
	provider.Capabilities = maps.Clone(provider.Capabilities)
	r.providers[provider.Type] = provider
	r.order = append(r.order, provider.Type)
	return sync.OnceFunc(func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.providers, provider.Type)
		index := slices.Index(r.order, provider.Type)
		r.order = slices.Delete(r.order, index, index+1)
	}), nil
}

func (r *Registry) Lookup(typ string) (Provider, bool) {
	if r == nil {
		return Provider{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	provider, ok := r.providers[typ]
	provider.Capabilities = maps.Clone(provider.Capabilities)
	return provider, ok
}

func (r *Registry) List() []Provider {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	providers := make([]Provider, 0, len(r.providers))
	for _, typ := range r.order {
		provider := r.providers[typ]
		provider.Capabilities = maps.Clone(provider.Capabilities)
		providers = append(providers, provider)
	}
	r.mu.RUnlock()
	return providers
}

type ConnectedIdentity struct {
	Address       string `json:"address"`
	DisplayName   string `json:"displayName,omitempty"`
	Primary       bool   `json:"isPrimary"`
	CanSend       bool   `json:"canSend"`
	SignatureText string `json:"signatureText,omitempty"`
	SignatureHTML string `json:"signatureHtml,omitempty"`
}

type ConnectedAccount struct {
	Identities           []ConnectedIdentity `json:"identities,omitempty"`
	Address              string     `json:"address"`
	DisplayName          string     `json:"displayName"`
	AuthorizationSubject string     `json:"authorizationSubject"`
	Credential           Credential `json:"credential"`
}

func (p Provider) Connect(ctx context.Context, address, displayName, providerName string) (ConnectedAccount, error) {
	if p.Invoke == nil {
		return ConnectedAccount{}, ErrUnsupported
	}
	if err := ctx.Err(); err != nil {
		return ConnectedAccount{}, err
	}
	account := Account{ProviderName: providerName}
	var out ConnectedAccount
	if err := p.Invoke(ctx, "connect", account, map[string]any{"address": address, "displayName": displayName}, &out); err != nil {
		return ConnectedAccount{}, err
	}
	if p.Type == "" || out.Credential.Provider != p.Type || strings.TrimSpace(out.Address) == "" {
		return ConnectedAccount{}, ErrCredentials
	}
	return out, nil
}
