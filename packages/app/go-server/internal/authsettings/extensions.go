package authsettings

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/config"
)

var authEndpointPattern = regexp.MustCompile(`^/[a-z][a-z0-9-]*(/[a-z][a-z0-9-]*)*$`)

type typeSource struct {
	owner  string
	invoke func(context.Context, any, any) error
}

func (r *SignInRegistry) RegisterTypes(owner string, kinds []string, invoke func(context.Context, any, any) error) error {
	grant := r.grants[owner].AuthenticatorTypes
	for _, kind := range kinds {
		if _, ok := grant[kind]; !ok {
			return fmt.Errorf("pluginSignInGrants does not permit authenticator type %q for %s", kind, owner)
		}
	}
	if len(grant) > 0 {
		r.types = append(r.types, typeSource{owner, invoke})
	}
	return nil
}

type typeDescription struct {
	Type, Label        string
	Testable, Multiple bool
	IdentityFields     []string
	Fields             []map[string]any
}

type extensionType struct {
	ctx                context.Context
	source             typeSource
	paths              []string
	declared, testable bool
}

type extensionBuild struct {
	IDs, Endpoints      []string
	ProviderID, Problem string
	Providers           []map[string]any
	PublicSignIn        *publicSignIn
	bound               []provider
}

func (s *service) types(ctx context.Context) ([]definition, error) {
	r := s.hooks.SignInRegistry
	if r == nil || len(r.types) == 0 {
		return definitions, nil
	}
	all := slices.Clone(definitions)
	for _, source := range r.types {
		var views []typeDescription
		if err := source.invoke(ctx, map[string]string{"action": "list"}, &views); err != nil {
			return nil, fmt.Errorf("could not read authenticator types for %s", source.owner)
		}
		for _, view := range views {
			paths, ok := r.grants[source.owner].AuthenticatorTypes[view.Type]
			if !ok || slices.ContainsFunc(all, func(d definition) bool { return d.id == view.Type }) {
				return nil, fmt.Errorf("unauthorized authenticator type for %s", source.owner)
			}
			ext := &extensionType{ctx: ctx, source: source, paths: paths, testable: view.Testable}
			d := definition{id: view.Type, label: view.Label, multiple: view.Multiple, identity: view.IdentityFields, extension: ext}
			if d.label == "" {
				d.label = d.id
			}
			for _, v := range s.cfg.PluginVariants() {
				if v.Path() != "auth.authenticators" || v.Variant != d.id {
					continue
				}
				if v.Owner != source.owner || v.By != "type" {
					return nil, fmt.Errorf("invalid authenticator variant owner for %s", d.id)
				}
				ext.declared = true
				for _, spec := range view.Fields {
					path := text(spec["path"])
					if path == "enabled" || !slices.Contains(v.Fields, path) || d.field(path) != nil || strings.Contains(path, ".") {
						return nil, fmt.Errorf("invalid authenticator field for %s", d.id)
					}
					f := field{path: path, kind: text(spec["type"]), required: spec["required"] == true, secret: slices.Contains(v.Secret, path) || new(config.Inspection).IsSensitive(path), readonly: !slices.Contains(v.Writable, path), custom: spec}
					if f.secret {
						delete(spec, "default")
					}
					f.fallback = spec["default"]
					spec["secret"] = f.secret
					f.choices, _ = spec["enum"].([]any)
					delete(spec, "enum")
					d.fields = append(d.fields, f)
				}
			}
			all = append(all, d)
		}
	}
	return all, nil
}

func (state snapshot) definition(kind string) *definition {
	for i := range state.types {
		if state.types[i].id == kind {
			return &state.types[i]
		}
	}
	return nil
}

func (s *service) entryDefinition(state snapshot, kind string) *definition {
	if d := state.definition(kind); d != nil {
		return d
	}
	// A plugin can unregister its runtime type while its configuration variant remains installed.
	d := &definition{id: kind, label: kind}
	for _, v := range s.cfg.PluginVariants() {
		if v.Path() != "auth.authenticators" || v.By != "type" || v.Variant != kind {
			continue
		}
		for _, key := range v.Fields {
			if key == "enabled" || key == "type" || strings.Contains(key, ".") {
				continue
			}
			d.fields = append(d.fields, field{path: key, secret: slices.Contains(v.Secret, key) || new(config.Inspection).IsSensitive(key), readonly: !slices.Contains(v.Writable, key)})
		}
		break
	}
	return d
}

func (s *service) projected(d *definition, name string, values map[string]any) map[string]any {
	result := map[string]any{"type": d.id, "enabled": values["enabled"] != false}
	for _, f := range d.fields {
		value := values[f.path]
		if value == nil {
			continue
		}
		if f.secret {
			result[f.path] = config.Redacted
			continue
		}
		value = s.cfg.MaskVariantValue(group+name+"."+f.path, value)
		for _, other := range d.fields {
			if other.secret {
				value = redactValue(value, text(values[other.path]))
			}
		}
		result[f.path] = value
	}
	return result
}

func (s *service) invokeType(d *definition, action, name string, entry map[string]any, accepted [][2]any, path string, out any) error {
	app := s.cfg.App
	return d.extension.source.invoke(d.extension.ctx, map[string]any{"action": action, "name": name, "entry": entry, "accepted": accepted, "path": path,
		"app": map[string]string{"name": app.Name, "publicOrigin": app.PublicOrigin, "publicBasePath": app.PublicBasePath}}, out)
}

func (s *service) buildType(d *definition, a *authenticator, accepted map[string][][2]any, owners map[string]string) string {
	entry := s.projected(d, a.name, a.values)
	var built extensionBuild
	if err := s.invokeType(d, "build", a.name, entry, accepted[d.id], "", &built); err != nil {
		return "The authenticator could not be started."
	}
	if built.Problem != "" {
		return built.Problem
	}
	for _, path := range built.Endpoints {
		if !slices.Contains(d.extension.paths, path) || owners["path/"+path] != "" {
			return "The authenticator endpoint is not available."
		}
	}
	for _, id := range built.IDs {
		if id == "" || owners["plugin/"+id] != "" {
			return "Another authenticator already provides this plugin."
		}
	}
	if problem := s.bindProviders(d, a, &built, owners); problem != "" {
		return problem
	}
	for _, path := range built.Endpoints {
		owners["path/"+path] = a.name
	}
	for _, id := range built.IDs {
		owners["plugin/"+id] = a.name
	}
	accepted[d.id] = append(accepted[d.id], [2]any{a.name, entry})
	a.built = &built
	if built.ProviderID != "" {
		a.id = built.ProviderID
	}
	a.label = a.name
	if d.label != d.id {
		a.label = d.label
	}
	if built.PublicSignIn != nil && built.PublicSignIn.Label != "" {
		a.label = built.PublicSignIn.Label
	}
	return ""
}

func (d *definition) testable() bool {
	return d != nil && (d.id == "oidc" || d.extension != nil && d.extension.testable)
}

func (s *service) checkType(d *definition, name string, values map[string]any) string {
	if len(values) == 0 {
		return ""
	}
	var result struct{ Problem string }
	if err := s.invokeType(d, "check", name, s.projected(d, name, values), nil, "", &result); err != nil {
		return "The authenticator settings could not be validated."
	}
	return result.Problem
}

func (s *service) registerAuthenticatorEndpoints(mux *http.ServeMux) error {
	r := s.hooks.SignInRegistry
	if r == nil {
		return nil
	}
	for _, source := range r.types {
		for kind, paths := range r.grants[source.owner].AuthenticatorTypes {
			for _, path := range paths {
				if s.hooks.ExternalAuth == nil {
					return fmt.Errorf("authenticator endpoint requires authentication service")
				}
				route := "/api/auth" + path
				for _, method := range []string{"GET", "POST"} {
					if _, pattern := mux.Handler(&http.Request{Method: method, URL: &url.URL{Path: route}}); pattern != "" {
						return fmt.Errorf("authenticator endpoint %s already registered", path)
					}
				}
				s.hooks.ExternalAuth.RegisterExternalSignIn(mux, "GET "+route, func(w http.ResponseWriter, r *http.Request) {
					state, err := s.load(r.Context())
					if err != nil {
						apierror.Write(w, r, err)
						return
					}
					for _, entry := range s.compile(state) {
						if entry.kind != kind || entry.built == nil || !slices.Contains(entry.built.Endpoints, path) {
							continue
						}
						d := state.definition(kind)
						var response struct{ Body json.RawMessage }
						err = s.invokeType(d, "endpoint", entry.name, s.projected(d, entry.name, entry.values), nil, path, &response)
						if err != nil || len(response.Body) == 0 {
							http.Error(w, "Authenticator unavailable", http.StatusInternalServerError)
							return
						}
						w.Header().Set("Cache-Control", "no-store")
						w.Header().Set("Content-Type", "application/json; charset=utf-8")
						_, _ = w.Write(response.Body)
						return
					}
					http.NotFound(w, r)
				})
			}
		}
	}
	return nil
}
