package tsroutes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"nocobase.local/server/internal/mailtransport"
)

type mailDefinition struct {
	Type, Label  string
	Capabilities map[string]bool
}

func (s *serviceRuntime) registerMail(definitions []mailDefinition) error {
	if s.options.MailProviders == nil {
		return errors.New("mail provider registration is not granted")
	}
	for _, definition := range definitions {
		provider := mailtransport.Provider{Type: definition.Type, Label: definition.Label, Capabilities: definition.Capabilities}
		provider.Invoke = func(ctx context.Context, method string, account mailtransport.Account, input, output any) error {
			return s.invokeMail(ctx, definition.Type, method, account, input, output)
		}
		release, err := s.options.MailProviders.Register(provider)
		if err != nil {
			return err
		}
		s.releases = append(s.releases, release)
	}
	return nil
}

func (s *serviceRuntime) invokeMail(ctx context.Context, typ, method string, account mailtransport.Account, input, output any) error {
	if !s.ready.Load() {
		return errors.New("mail provider is not ready")
	}
	payload, err := json.Marshal(map[string]any{"mail": map[string]any{
		"method": method, "input": input, "publicBasePath": s.options.PublicBasePath,
		"account": map[string]any{"id": account.ID, "address": account.Address, "credentialReference": account.CredentialReference,
			"provider": map[string]string{"type": typ, "name": account.ProviderName}},
	}})
	if err != nil {
		return err
	}
	instance, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := instance.requestContext(ctx)
	defer cancel()
	raw, err := invokeService(ctx, instance, payload)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("mail provider %q could not perform %s", typ, method)
	}
	var result struct {
		OK    bool                         `json:"ok"`
		Value json.RawMessage              `json:"value"`
		Error *mailtransport.ProviderError `json:"error"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return err
	}
	if !result.OK {
		if result.Error == nil || result.Error.Code == "" {
			return errors.New("invalid mail provider failure")
		}
		return result.Error
	}
	if output == nil {
		return nil
	}
	return json.Unmarshal(result.Value, output)
}
