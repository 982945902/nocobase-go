package authsettings

import (
	"cmp"
	"context"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/tsvariants"
)

func (s *service) providerConfigured(p provider) bool {
	if len(p.missing) > 0 {
		return false
	}
	if s.hooks.ProviderAvailable != nil {
		return s.hooks.ProviderAvailable(p.id, p.kind)
	}
	return providerSupported(p)
}

func (s *service) providerAvailable(p provider) bool {
	return s.providerConfigured(p) && (s.hooks.ProviderAvailable != nil || s.hooks.ExternalAuth != nil && s.appOrigin() != "")
}

func (s *service) getProviders(w http.ResponseWriter, r *http.Request, _ string, _ bool) error {
	state, err := s.load(r.Context())
	if err != nil {
		return err
	}
	contributions, err := s.hooks.SignInRegistry.view(r.Context(), false)
	if err != nil {
		return err
	}
	entries := s.compile(state)
	labels := catalogFor(localeOf(r))
	results, active := []map[string]any{}, []map[string]any{}
	for _, entry := range entries {
		if entry.status != "active" {
			continue
		}
		label := entry.label
		if def := typeOf(entry.kind); def != nil && !isProvider(entry.kind) {
			label = cmp.Or(labels.Types[entry.kind], def.label)
		}
		active = append(active, map[string]any{"name": entry.name, "type": entry.kind, "label": label})
	}
	for _, p := range providers(s.cfg, entries) {
		if slices.Contains(contributions.Hidden, p.id) || !s.providerConfigured(p) {
			continue
		}
		view := map[string]any{"id": p.id, "name": p.name, "type": p.kind}
		if p.managed != nil {
			view["authenticatorType"] = p.managed.kind
			if p.visibleEntry() {
				view["label"] = p.publicLabel(localeOf(r))
			}
		}
		results = append(results, view)
	}
	return jsonResponse(w, 200, map[string]any{"data": results, "meta": map[string]any{"total": len(results), "authenticators": active}})
}

func (s *service) otherSignIn(ctx context.Context, state snapshot, locale string) (bool, error) {
	contributions, err := s.hooks.SignInRegistry.view(ctx, true)
	if err != nil {
		return false, err
	}
	for _, m := range contributions.Methods {
		if m.SignInEntry && m.Status == "enabled" {
			return true, nil
		}
	}
	for _, p := range providers(s.cfg, s.compile(state)) {
		if p.managed != nil && p.managed.built != nil && (!p.visibleEntry() || !p.managed.built.PublicSignIn.fallback()) {
			continue
		}
		if !slices.Contains(contributions.Hidden, p.id) && s.providerAvailable(p) {
			return true, nil
		}
	}
	if s.hooks.SignInMethod != nil {
		method, err := s.hooks.SignInMethod(ctx, s.db, s.cfg, locale)
		return method != nil && !slices.Contains(contributions.Hidden, text(method["name"])), err
	}
	return false, nil
}

func (s *service) linkedCounts(ctx context.Context, entries []authenticator) (map[string]int, error) {
	ids := map[string]bool{}
	for _, a := range entries {
		if a.id != "" {
			ids[a.id] = true
		}
	}
	result := make(map[string]int, len(ids))
	if len(ids) == 0 {
		return result, nil
	}
	args := make([]any, 0, len(ids))
	for id := range ids {
		args = append(args, id)
	}
	provider := `"provider_id"`
	if database.IsMySQL(s.db) {
		provider = `CAST("provider_id" AS BINARY)`
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+provider+`, COUNT(*) FROM "account" WHERE "provider_id" IN (?`+strings.Repeat(",?", len(args)-1)+`) GROUP BY `+provider, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		result[id] = n
	}
	return result, rows.Err()
}

func (s *service) references(name string) []map[string]string {
	result := []map[string]string{}
	channels := record(s.cfg.Setting("notification.channels").Value)
	for _, id := range slices.Sorted(maps.Keys(channels)) {
		if referencesAuthenticator(record(channels[id]), name) {
			result = append(result, map[string]string{"section": "notification.channels", "name": id, "label": "Notification channel " + id})
		}
	}
	return result
}

func referencesAuthenticator(values map[string]any, name string) bool {
	for key, value := range values {
		if (key == "authenticator" || key == "authenticatorName") && value == name {
			return true
		}
		if child, ok := value.(map[string]any); ok && referencesAuthenticator(child, name) {
			return true
		}
	}
	return false
}

func (s *service) getAuthenticators(w http.ResponseWriter, r *http.Request, _ string, canConfigure bool) error {
	view, err := s.authenticatorCatalog(r, canConfigure, false)
	if err != nil {
		return err
	}
	return jsonResponse(w, 200, view)
}
func (s *service) authenticatorCatalog(r *http.Request, canConfigure, script bool) (map[string]any, error) {
	state, err := s.load(r.Context())
	if err != nil {
		return nil, err
	}
	entries := s.compile(state)
	counts, err := s.linkedCounts(r.Context(), entries)
	if err != nil {
		return nil, err
	}
	labels := catalogFor(localeOf(r))
	result, types := []map[string]any{}, []map[string]any{}
	seen := map[string]bool{}
	for _, entry := range entries {
		if !script {
			seen[entry.kind] = true
		}
		prefix := group + entry.name + "."
		deployed := s.cfg.Auth.Authenticators[entry.name] != nil
		stored := false
		for path := range state.entries {
			if strings.HasPrefix(path, prefix) {
				stored = true
				break
			}
		}
		values, secrets := map[string]any{}, map[string]bool{}
		readonly := []string{}
		hints := []map[string]string{}
		def := s.entryDefinition(state, entry.kind)
		label := cmp.Or(labels.Types[entry.kind], def.label)
		if s.configured(prefix+"enabled").Locked || s.configured(prefix+"enabled").Source == "env" {
			readonly = append(readonly, "enabled")
		}
		visible := s.projected(def, entry.name, entry.values)
		if def.extension != nil {
			if err := s.invokeType(def, "hints", entry.name, visible, nil, "", &hints); err != nil {
				return nil, err
			}
		}
		for _, f := range def.fields {
			value := visible[f.path]
			if f.secret {
				secrets[f.path] = text(entry.values[f.path]) != ""
			} else if value != nil {
				values[f.path] = value
			}
			setting := s.configured(prefix + f.path)
			if f.readonly || setting.Locked || setting.Source == "env" {
				readonly = append(readonly, f.path)
			}
		}
		if entry.kind == "username" {
			readonly = append(readonly, "displayUsername")
			values["displayUsername"] = flag(entry.values["displayUsername"], false)
		}
		if isProvider(entry.kind) && entry.id != "" {
			hints = append(hints, map[string]string{"label": labels.Callback, "value": s.callback(entry.id)})
		}
		var diagnostic any
		if entry.problem != "" {
			diagnostic = entry.problem
		}
		source := s.origin(state, prefix+"type")["source"]
		if source == "default" {
			source = "code"
		}
		if script {
			result = append(result, map[string]any{"name": entry.name, "type": entry.kind, "providerId": entry.id, "enabled": entry.values["enabled"] != false, "status": entry.status, "diagnostic": diagnostic, "source": source, "inDeployment": deployed, "stored": stored, "deletable": !deployed && !s.configured(prefix+"type").Locked, "values": values, "secrets": secrets, "readonlyFields": readonly, "hints": hints, "references": s.references(entry.name)})
			continue
		}
		result = append(result, map[string]any{"name": entry.name, "type": entry.kind, "typeLabel": label, "enabled": entry.values["enabled"] != false, "status": entry.status, "diagnostic": diagnostic,
			"source": source, "deletable": !deployed && !s.configured(prefix+"type").Locked, "restorable": deployed && stored, "values": values, "secrets": secrets, "readonlyFields": readonly, "callbackHints": hints, "linkedAccountCount": counts[entry.id], "usedBy": s.references(entry.name), "testable": def.testable()})
	}
	for _, d := range state.types {
		fields := []map[string]any{}
		for _, f := range d.fields {
			if f.readonly {
				continue
			}
			if f.custom != nil {
				fields = append(fields, f.custom)
				continue
			}
			item := map[string]any{"path": f.path, "type": f.kind, "label": cmp.Or(labels.Fields[f.path], f.label), "required": f.required, "secret": f.secret}
			hint := f.path + "Hint"
			if d.id == "social" && f.path == "label" {
				hint = "socialLabelHint"
			}
			if description := labels.Fields[hint]; description != "" {
				item["description"] = description
			}
			switch f.path {
			case "issuer":
				item["placeholder"] = f.fallback
			case "discoveryUrl":
				item["placeholder"] = "https://sso.example.com/.well-known/openid-configuration"
			}
			if f.fallback != nil {
				item["default"] = f.fallback
			}
			if f.advanced {
				item["advanced"] = true
			}
			if len(f.options) > 0 {
				options := []map[string]string{}
				for _, option := range f.options {
					label := cmp.Or(labels.SignUp[option], socialNames[option])
					if label == "" {
						label = title(option)
					}
					options = append(options, map[string]string{"value": option, "label": label})
				}
				item["options"] = options
			}
			fields = append(fields, item)
		}
		identity := append([]string{}, d.identity...)
		if script {
			types = append(types, map[string]any{"type": d.id, "label": cmp.Or(labels.Types[d.id], d.label), "multiple": d.multiple, "declared": d.extension == nil || d.extension.declared, "testable": d.testable(), "identityFields": identity, "fields": fields})
			continue
		}
		types = append(types, map[string]any{"type": d.id, "label": cmp.Or(labels.Types[d.id], d.label), "multiple": d.multiple, "addable": s.cfg.StoreEnabled() && (d.extension == nil || d.extension.declared) && (d.multiple || !seen[d.id]), "testable": d.testable(), "identityFields": identity, "fields": fields})
	}
	if script {
		return map[string]any{"browserSession": true, "catalog": result, "types": types, "counts": counts, "revision": state.revision, "storeEnabled": s.cfg.StoreEnabled()}, nil
	}
	return map[string]any{"data": result, "meta": map[string]any{"total": len(result), "authenticatorTypes": types, "configuration": s.configuration(state, canConfigure)}}, nil
}

func redactValue(value any, secret string) any {
	switch v := value.(type) {
	case string:
		if secret != "" && strings.Contains(v, secret) {
			return "[redacted]"
		}
		if parsed, err := url.Parse(v); err == nil && parsed.Host != "" && (parsed.RawQuery != "" || parsed.User != nil) {
			parsed.RawQuery = ""
			parsed.User = nil
			return parsed.String()
		}
	case []any:
		result := make([]any, len(v))
		for i, element := range v {
			result[i] = redactValue(element, secret)
		}
		return result
	case []string:
		result := make([]any, len(v))
		for i, element := range v {
			result[i] = redactValue(element, secret)
		}
		return result
	}
	return value
}

func missingAuthenticator() error {
	return fault(apierror.NotFoundStatus, "AUTHENTICATION_AUTHENTICATOR_NOT_FOUND", "Authenticator not found.", nil)
}

func (s *service) createAuthenticator(w http.ResponseWriter, r *http.Request, actor string, _ bool) error {
	return s.mutateAuthenticator(w, r, actor, "create")
}
func (s *service) patchAuthenticator(w http.ResponseWriter, r *http.Request, actor string, _ bool) error {
	return s.mutateAuthenticator(w, r, actor, "patch")
}
func (s *service) deleteAuthenticator(w http.ResponseWriter, r *http.Request, actor string, _ bool) error {
	return s.mutateAuthenticator(w, r, actor, "delete")
}

func (s *service) prepareAuthenticator(w http.ResponseWriter, r *http.Request, action string) (*AuthenticatorWrite, error) {
	if err := s.checkStore(); err != nil {
		return nil, err
	}
	input := map[string]any{"revision": r.URL.Query().Get("revision")}
	name := r.PathValue("name")
	if action != "delete" {
		var err error
		input, err = decode(w, r)
		if err != nil {
			return nil, err
		}
		allowed := []string{"revision", "enabled", "values"}
		if action == "create" {
			allowed = append(allowed, "name", "type")
			name = text(input["name"])
		} else {
			allowed = append(allowed, "restore", "confirmIdentityChange")
		}
		if err := validateBody(input, allowed); err != nil {
			return nil, err
		}
	}
	revision := text(input["revision"])
	if revision == "" || name == "" || len(name) > 64 {
		return nil, badRequest("An authenticator name and revision are required.")
	}
	state, err := s.load(r.Context())
	if err != nil {
		return nil, err
	}
	if state.revision != revision {
		return nil, revisionConflict(state.revision)
	}
	existing := s.entry(state, name)
	prefix := group + name + "."
	deployed := s.cfg.Auth.Authenticators[name] != nil
	change := map[string]any{}
	create := action == "create"
	restore := input["restore"] == true
	if create {
		if !namePattern.MatchString(name) || name == "credential" || name != input["name"] {
			return nil, badRequest("Invalid authenticator name.")
		}
		if existing != nil {
			return nil, fault(apierror.AlreadyExists, "AUTHENTICATION_AUTHENTICATOR_NAME_TAKEN", "An authenticator already uses this name.", nil)
		}
		def := state.definition(text(input["type"]))
		if def == nil || def.extension != nil && !def.extension.declared {
			return nil, fault(apierror.InvalidArgument, "AUTHENTICATION_AUTHENTICATOR_TYPE_UNKNOWN", "Unknown authenticator type.", nil)
		}
		if !def.multiple {
			for _, other := range s.compile(state) {
				if other.kind == def.id {
					return nil, fault(apierror.FailedPrecondition, "AUTHENTICATION_AUTHENTICATOR_SINGLETON_EXISTS", "This authenticator type already exists.", map[string]any{"name": other.name})
				}
			}
		}
		change[prefix+"type"] = def.id
	} else if existing == nil {
		return nil, missingAuthenticator()
	}
	if action == "delete" {
		if deployed || s.configured(prefix+"type").Locked || s.configured(prefix+"type").Source == "env" {
			return nil, fault(apierror.FailedPrecondition, "AUTHENTICATION_AUTHENTICATOR_NOT_DELETABLE", "The deployment defines this authenticator.", nil)
		}
		if used := s.references(name); len(used) > 0 {
			return nil, fault(apierror.FailedPrecondition, "AUTHENTICATION_AUTHENTICATOR_IN_USE", "Another setting uses this authenticator.", map[string]any{"usedBy": used})
		}
	}
	if restore && !deployed {
		return nil, fault(apierror.FailedPrecondition, "AUTHENTICATION_AUTHENTICATOR_NOT_RESTORABLE", "The deployment has no definition to restore.", nil)
	}
	d := state.definition(text(existing["type"]))
	if create {
		d = state.definition(text(change[prefix+"type"]))
	}
	if action == "delete" || restore {
		for path := range state.entries {
			if strings.HasPrefix(path, prefix) {
				change[path] = nil
			}
		}
	} else {
		if enabled, ok := input["enabled"]; ok {
			change[prefix+"enabled"] = enabled
		}
		values, err := draftValues(name, d, record(input["values"]))
		if err != nil {
			return nil, err
		}
		maps.Copy(change, values)
		for path, value := range change {
			if create {
				if value == nil {
					delete(change, path)
				}
				continue
			}
			base := s.configured(path).BaseValue
			_, stored := state.entries[path]
			if value == nil || reflect.DeepEqual(value, base) {
				if stored {
					change[path] = nil
				} else {
					delete(change, path)
				}
			} else if reflect.DeepEqual(value, s.effective(state, path, nil)) && (!stored || s.configured(path).Source != "env") {
				delete(change, path)
			}
		}
	}
	next := draft(state, change)
	candidate := s.entry(next, name)
	if candidate != nil {
		if d != nil && d.extension != nil && !restore {
			if problem := s.checkType(d, name, record(input["values"])); problem != "" {
				return nil, configInvalid(group+name, problem)
			}
		}
		if requiresSecret(existing, candidate, change, prefix, s.cfg.Auth.Authenticators[name]) {
			return nil, fault(apierror.FailedPrecondition, "AUTHENTICATION_AUTHENTICATOR_SECRET_REQUIRED", "Enter the client secret again for the changed address.", map[string]any{"fields": []string{"clientSecret"}})
		}
		if d != nil && existing != nil && input["confirmIdentityChange"] != true {
			identity := []string{}
			for _, key := range d.identity {
				if !reflect.DeepEqual(existing[key], candidate[key]) {
					identity = append(identity, key)
				}
			}
			if len(identity) > 0 {
				id := name
				if d.id == "social" {
					id = text(existing["provider"])
				}
				counts, err := s.linkedCounts(r.Context(), []authenticator{{id: id}})
				if err != nil {
					return nil, err
				}
				if counts[id] > 0 {
					return nil, fault(apierror.FailedPrecondition, "AUTHENTICATION_IDENTITY_CHANGE_CONFIRM_REQUIRED", "Confirm changing how linked accounts are identified.", map[string]any{"fields": identity, "linkedAccountCount": counts[id]})
				}
			}
		}
	}
	if d != nil && d.extension != nil && candidate != nil {
		store := config.StoreSnapshot{Revision: next.revision, Entries: make(map[string]config.StoreEntry, len(next.entries))}
		for path, entry := range next.entries {
			if strings.HasPrefix(path, group) {
				store.Entries[path] = config.StoreEntry{Value: []byte(entry.plain), Sealed: entry.sealed != ""}
			}
		}
		for _, issue := range tsvariants.Validate(r.Context(), s.cfg, store, nil) {
			if issue.Level == "error" && (issue.Path == group+name || strings.HasPrefix(issue.Path, prefix)) {
				return nil, configInvalid(issue.Path, issue.Message)
			}
		}
	}
	before := s.compile(state)
	after := s.compile(next)
	previous := map[string]string{}
	for _, a := range before {
		previous[a.name] = a.status
	}
	for _, a := range after {
		if a.status == "error" && (a.name == name || previous[a.name] == "active") {
			return nil, configInvalid(group+a.name, a.problem)
		}
	}
	var had, has bool
	if s.setting(state, "passwordSignIn") == false {
		had, err = s.otherSignIn(r.Context(), state, localeOf(r))
		if err != nil {
			return nil, err
		}
		has, err = s.otherSignIn(r.Context(), next, localeOf(r))
		if err != nil {
			return nil, err
		}
		if had && !has {
			return nil, lastMethod(r)
		}
	}
	write := &AuthenticatorWrite{service: s, state: state, action: action, name: name, definition: d, input: input, change: change, before: before, after: after, had: had, has: has}
	for _, a := range after {
		if a.name == name {
			write.status = a.status
			break
		}
	}
	return write, nil
}

func (s *service) mutateAuthenticator(w http.ResponseWriter, r *http.Request, actor, action string) error {
	write, err := s.prepareAuthenticator(w, r, action)
	if err != nil {
		return err
	}
	if _, err = s.change(r.Context(), write.state, write.state.revision, actor, write.change); err != nil {
		return err
	}
	shadowed := []string{}
	for _, path := range slices.Sorted(maps.Keys(write.change)) {
		if s.configured(path).Source == "env" {
			shadowed = append(shadowed, path)
		}
	}
	result := map[string]any{"takesEffect": "now", "shadowed": shadowed, "status": write.status}
	if len(shadowed) > 0 {
		result["takesEffect"] = "shadowed"
		result["hint"] = "Environment variables keep some values in use."
	}
	code := 200
	if action == "create" {
		code = 201
	}
	return dataResponse(w, code, result)
}

func validateBody(input map[string]any, allowed []string) error {
	for key, value := range input {
		if !slices.Contains(allowed, key) {
			return badRequest("Unknown authenticator request field.")
		}
		switch key {
		case "enabled", "restore", "confirmIdentityChange":
			if _, ok := value.(bool); !ok {
				return badRequest(key + " must be a boolean.")
			}
		case "values":
			if record(value) == nil {
				return badRequest("values must be an object.")
			}
		default:
			if text(value) == "" {
				return badRequest(key + " must be non-empty text.")
			}
		}
	}
	if input["restore"] == true && (input["enabled"] != nil || input["values"] != nil) {
		return badRequest("restore cannot be combined with enabled or values.")
	}
	return nil
}

func draftValues(name string, d *definition, values map[string]any) (map[string]any, error) {
	prefix := group + name + "."
	result := make(map[string]any, len(values))
	for key, value := range values {
		var f *field
		if d != nil {
			f = d.field(key)
		}
		if f == nil || f.readonly {
			return nil, configInvalid(prefix+key, "Unknown or read-only authenticator field.")
		}
		if f.secret && (value == "" || value == "[redacted]") {
			continue
		}
		if message := checkField(*f, value); message != "" {
			return nil, configInvalid(prefix+key, message)
		}
		result[prefix+key] = value
	}
	return result, nil
}

func requiresSecret(previous, next, changes map[string]any, prefix string, deployed map[string]any) bool {
	secret := valueString(next["clientSecret"])
	if secret == "" || changes[prefix+"clientSecret"] == next["clientSecret"] {
		return false
	}
	target := credentialOrigins(next)
	for _, source := range []map[string]any{previous, deployed} {
		if valueString(source["clientSecret"]) != secret || next["type"] != source["type"] {
			continue
		}
		if next["type"] == "social" && (next["provider"] != source["provider"] || next["tenantId"] != source["tenantId"]) {
			continue
		}
		known := credentialOrigins(source)
		allowed := true
		for origin := range target {
			if !known[origin] {
				allowed = false
				break
			}
		}
		if allowed {
			return false
		}
	}
	return true
}

func credentialOrigins(entry map[string]any) map[string]bool {
	result := make(map[string]bool, len(endpointFields))
	for _, key := range endpointFields {
		if address, ok := endpoint(text(entry[key])); ok {
			result[strings.ToLower(address.Scheme+"://"+address.Host)] = true
		}
	}
	return result
}
