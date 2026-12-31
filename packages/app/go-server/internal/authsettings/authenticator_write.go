package authsettings

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

type AuthenticatorWrite struct {
	service                 *service
	state                   snapshot
	action, name            string
	definition              *definition
	input, change, proposed map[string]any
	before, after           []authenticator
	had, has                bool
	status                  any
	shadowed                []string
}

func (w *AuthenticatorWrite) Request(ctx context.Context) (map[string]any, string, error) {
	s, d := w.service, w.definition
	if d == nil {
		d = s.entryDefinition(w.state, text(s.entry(w.state, w.name)["type"]))
	}
	prefix := group + w.name + "."
	body := maps.Clone(w.input)
	entered := maps.Clone(record(body["values"]))
	if entered != nil {
		body["values"] = entered
	}
	fields := make([]map[string]any, 0, len(d.fields)+1)
	layers := make(map[string]any, len(d.fields)+2)
	w.proposed = maps.Clone(w.change)
	w.shadowed = []string{}
	shadowed := []map[string]string{}
	for _, path := range slices.Sorted(maps.Keys(w.change)) {
		if source := s.configured(path); source.Source == "env" {
			w.shadowed = append(w.shadowed, path)
			shadowed = append(shadowed, map[string]string{"path": path, "variable": source.Variable})
		}
	}
	current := s.entry(w.state, w.name)
	inherit := w.action != "probe" || text(current["type"]) == d.id
	secrets := []string{}
	for _, f := range d.fields {
		if f.secret {
			for _, value := range []any{current[f.path], entered[f.path], s.configured(prefix + f.path).BaseValue} {
				if secret := text(value); secret != "" && secret != "[redacted]" {
					secrets = append(secrets, secret)
				}
			}
		}
	}
	add := func(f field) {
		key := f.path
		path := prefix + key
		setting := s.configured(path)
		stored, exists := w.state.entries[path]
		var tokens []any
		project := func(value any) any {
			if value == nil {
				return nil
			}
			if f.secret {
				for index, known := range tokens {
					if reflect.DeepEqual(value, known) {
						return "credential:" + strconv.Itoa(index)
					}
				}
				tokens = append(tokens, value)
				return "credential:" + strconv.Itoa(len(tokens)-1)
			}
			if key == "type" || key == "enabled" {
				return value
			}
			value = s.cfg.MaskVariantValue(path, value)
			value = redactValue(value, "")
			for _, secret := range secrets {
				value = redactValue(value, secret)
			}
			return value
		}
		layer := map[string]any{}
		if inherit {
			if setting.BaseValue != nil {
				layer["base"] = project(setting.BaseValue)
			}
			if exists {
				value := stored.value()
				if stored.sealed != "" {
					value = s.effective(w.state, path, nil)
				}
				layer["stored"] = project(value)
			}
			if setting.Source == "env" {
				layer["override"] = project(setting.Value)
				layer["variable"] = setting.Variable
			}
		}
		if len(layer) > 0 {
			layers[key] = layer
		}
		if value, ok := entered[key]; ok && !(f.secret && (value == "" || value == "[redacted]")) {
			entered[key] = project(value)
		}
		if value, ok := w.change[path]; ok {
			w.proposed[path] = project(value)
		}
		if key != "type" {
			fields = append(fields, map[string]any{"path": key, "writable": !f.readonly, "secret": f.secret})
		}
	}
	add(field{path: "type"})
	add(field{path: "enabled"})
	for _, f := range d.fields {
		add(f)
	}
	states := func(list []authenticator) []map[string]string {
		out := make([]map[string]string, 0, len(list))
		for _, a := range list {
			out = append(out, map[string]string{"name": a.name, "type": a.kind, "status": a.status})
		}
		return out
	}
	id := w.name
	if d.id == "social" {
		id = text(current["provider"])
	}
	counts := map[string]int{}
	if w.action == "patch" && len(d.identity) > 0 && w.input["confirmIdentityChange"] != true {
		var err error
		counts, err = s.linkedCounts(ctx, []authenticator{{id: id}})
		if err != nil {
			return nil, "", err
		}
	}
	data := map[string]any{"browserSession": true, "mutation": map[string]any{"unavailable": w.definition == nil, "name": w.name, "type": d.id, "fields": fields, "multiple": d.multiple, "identityFields": d.identity, "layers": layers, "before": states(w.before), "after": states(w.after), "shadowed": shadowed, "counts": counts, "providerId": id, "hadSignIn": w.had, "hasSignIn": w.has, "references": s.references(w.name)}}
	if w.action == "delete" {
		return data, "", nil
	}
	raw, err := json.Marshal(body)
	return data, string(raw), err
}

func (w *AuthenticatorWrite) Finish(ctx context.Context, actor string, plan *SettingsPlan, status int, body *string) error {
	invalid := errors.New("invalid authenticator update proposal")
	expectedStatus := 200
	if w.action == "create" {
		expectedStatus = 201
	}
	if plan == nil || actor == "" || actor != plan.Actor || plan.Revision != w.state.revision || plan.Changes == nil || w.proposed == nil || status != expectedStatus || body == nil {
		return invalid
	}
	path := group + w.name
	switch {
	case w.action == "delete" || w.input["restore"] == true:
		if len(w.change) == 0 {
			if len(plan.Changes) != 0 {
				return invalid
			}
		} else if len(plan.Changes) != 1 || plan.Changes[0].Path != path || plan.Changes[0].Op != "unset" || plan.Changes[0].Value != nil {
			return invalid
		}
	case w.action == "create":
		if len(plan.Changes) != 1 || plan.Changes[0].Path != path || plan.Changes[0].Op != "set" {
			return invalid
		}
		var values map[string]any
		if json.Unmarshal(plan.Changes[0].Value, &values) != nil || len(values) != len(w.proposed) {
			return invalid
		}
		for key, v := range values {
			expected, ok := w.proposed[path+"."+key]
			if !ok || !reflect.DeepEqual(expected, v) {
				return invalid
			}
		}
	default:
		if len(plan.Changes) != len(w.proposed) {
			return invalid
		}
		for _, op := range plan.Changes {
			v, ok := w.proposed[op.Path]
			if !ok || !strings.HasPrefix(op.Path, path+".") {
				return invalid
			}
			var value any
			if v == nil {
				if op.Op != "unset" || op.Value != nil {
					return invalid
				}
			} else if op.Op != "set" || json.Unmarshal(op.Value, &value) != nil || !reflect.DeepEqual(value, v) {
				return invalid
			}
			delete(w.proposed, op.Path)
		}
	}
	var reply struct {
		Data struct {
			TakesEffect string
			Shadowed    []string
			Status      any
		}
	}
	effect := "now"
	if len(w.shadowed) > 0 {
		effect = "shadowed"
	}
	if json.Unmarshal([]byte(*body), &reply) != nil || reply.Data.TakesEffect != effect || reply.Data.Shadowed == nil || !slices.Equal(reply.Data.Shadowed, w.shadowed) || reply.Data.Status != w.status {
		return invalid
	}
	w.proposed = nil
	_, err := w.service.change(ctx, w.state, plan.Revision, actor, w.change)
	return err
}
