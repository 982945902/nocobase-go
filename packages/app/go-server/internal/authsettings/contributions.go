package authsettings

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

type SignInMethod struct {
	ID, Config, AuthenticatorType, DetailsPath string
	Title, Description, EntryTitle             any
	SignInEntry                                bool
	Status, ConfigPath                         string
	EntryLabel                                 map[string]any
}

type SignInView struct {
	Methods []SignInMethod
	Hidden  []string
}

type oauthGrant struct {
	Type             string `json:"type"`
	Entry            string `json:"entry"`
	Kind             string `json:"kind"`
	AuthorizationURL string `json:"authorizationUrl"`
	TokenURL         string `json:"tokenUrl"`
	UserInfoURL      string `json:"userInfoUrl"`
	DiscoveryURL     string `json:"discoveryUrl"`
}

type signInGrant struct {
	Methods            []string              `json:"methods"`
	HiddenProviders    []string              `json:"hiddenProviders"`
	AuthenticatorTypes map[string][]string   `json:"authenticatorTypes"`
	OAuthProviders     map[string]oauthGrant `json:"oauthProviders"`
}

type signInSource struct {
	owner string
	read  func(context.Context, bool) (SignInView, error)
}

// SignInRegistry is populated during provider boot. Changes inside a plugin's
// registry remain visible, but cannot claim a different method or provider.
type SignInRegistry struct {
	grants  map[string]signInGrant
	sources []signInSource
	types   []typeSource
}

func NewSignInRegistry(raw any, owners []string) (*SignInRegistry, error) {
	r := &SignInRegistry{}
	if raw != nil {
		data, err := json.Marshal(raw)
		if err != nil {
			return nil, err
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&r.grants); err != nil {
			return nil, fmt.Errorf("pluginSignInGrants: %w", err)
		}
	}
	reserved := map[string]bool{"password": true, "device": true, "api-key": true, "ldap": true, "sso": true, "social": true, "twoFactor": true, "passkey": true}
	claimed, endpoints := map[string]bool{}, map[string]bool{}
	oauthIDs := map[string]bool{}
	for owner, grant := range r.grants {
		if !slices.Contains(owners, owner) || len(grant.Methods)+len(grant.HiddenProviders)+len(grant.AuthenticatorTypes) == 0 {
			return nil, fmt.Errorf("invalid pluginSignInGrants for %q", owner)
		}
		for _, names := range [][]string{grant.Methods, grant.HiddenProviders} {
			for i, id := range names {
				if id == "" || strings.TrimSpace(id) != id || strings.Contains(id, "*") || slices.Contains(names[:i], id) {
					return nil, fmt.Errorf("invalid pluginSignInGrants identifier for %s", owner)
				}
			}
		}
		for kind, paths := range grant.AuthenticatorTypes {
			if !namePattern.MatchString(kind) || typeOf(kind) != nil || claimed[kind] {
				return nil, fmt.Errorf("invalid or duplicate authenticator type %q", kind)
			}
			claimed[kind] = true
			for _, path := range paths {
				if !authEndpointPattern.MatchString(path) || endpoints[path] {
					return nil, fmt.Errorf("invalid or duplicate authenticator endpoint %q", path)
				}
				endpoints[path] = true
			}
		}
		for id, binding := range grant.OAuthProviders {
			_, authorized := grant.AuthenticatorTypes[binding.Type]
			if !authorized || !namePattern.MatchString(binding.Entry) || !providerPattern.MatchString(id) || id == "credential" || oauthIDs[id] || !binding.valid(id) {
				return nil, fmt.Errorf("invalid or duplicate OAuth provider grant %q", id)
			}
			oauthIDs[id] = true
		}
		for _, id := range grant.Methods {
			if reserved[id] {
				return nil, fmt.Errorf("sign-in method %q is already registered", id)
			}
			reserved[id] = true
		}
	}
	const ldap = "@nocobase/app-plugin-auth-ldap"
	if slices.Contains(owners, ldap) {
		if _, ok := r.grants[ldap]; ok {
			return nil, fmt.Errorf("cannot override the LDAP sign-in grant")
		}
		if r.grants == nil {
			r.grants = make(map[string]signInGrant)
		}
		r.grants[ldap] = signInGrant{Methods: []string{"ldap"}}
	}
	return r, nil
}

func (r *SignInRegistry) validate(owner string, view SignInView) error {
	grant := r.grants[owner]
	for _, method := range view.Methods {
		if !slices.Contains(grant.Methods, method.ID) {
			return fmt.Errorf("pluginSignInGrants does not permit method %q for %s", method.ID, owner)
		}
	}
	for _, id := range view.Hidden {
		if !slices.Contains(grant.HiddenProviders, id) {
			return fmt.Errorf("pluginSignInGrants does not permit hiding provider %q for %s", id, owner)
		}
	}
	return nil
}

func (r *SignInRegistry) Register(owner string, initial SignInView, read func(context.Context, bool) (SignInView, error)) error {
	if err := r.validate(owner, initial); err != nil {
		return err
	}
	if _, ok := r.grants[owner]; ok {
		r.sources = append(r.sources, signInSource{owner, read})
	}
	return nil
}

func (r *SignInRegistry) view(ctx context.Context, describe bool) (SignInView, error) {
	var result SignInView
	if r != nil {
		for _, source := range r.sources {
			view, err := source.read(ctx, describe)
			if err != nil {
				return SignInView{}, err
			}
			if err := r.validate(source.owner, view); err != nil {
				return SignInView{}, err
			}
			result.Methods = append(result.Methods, view.Methods...)
			result.Hidden = append(result.Hidden, view.Hidden...)
		}
	}
	return result, nil
}
