package authsettings

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
)

type SettingsPlan struct {
	Actor    string `json:"actor"`
	Revision string `json:"expectedRevision"`
	Changes  []struct {
		Path  string          `json:"path"`
		Op    string          `json:"op"`
		Value json.RawMessage `json:"value"`
	} `json:"changes"`
}

func (w *SettingsWrite) Request(ctx context.Context) (map[string]any, string, error) {
	s := w.service
	data, err := s.settingsView(ctx, draft(w.state, w.values), true, true)
	if err != nil {
		return nil, "", err
	}
	type leaf struct {
		Current  any    `json:"current,omitempty"`
		Base     any    `json:"base,omitempty"`
		Stored   any    `json:"stored,omitempty"`
		Variable string `json:"variable,omitempty"`
	}
	layers := make(map[string]leaf, len(w.input))
	for _, f := range settingFields {
		if _, ok := w.input[f.name]; !ok {
			continue
		}
		entry := s.configured(f.path)
		v := leaf{Current: s.effective(w.state, f.path, nil), Base: entry.BaseValue, Variable: entry.Variable}
		if st, ok := w.state.entries[f.path]; ok {
			v.Stored = st.value()
		}
		layers[f.path] = v
	}
	data["patch"] = map[string]any{"layers": layers, "passwordSignIn": s.setting(w.state, "passwordSignIn"), "otherSignIn": w.otherSignIn, "mailer": s.setting(w.state, "passwordResetMailer"), "change": w.change(nil)}
	body, err := json.Marshal(w.input)
	return data, string(body), err
}

func (w *SettingsWrite) Finish(ctx context.Context, actor string, plan *SettingsPlan, body *string) error {
	invalid := errors.New("invalid authentication settings proposal")
	if plan == nil || plan.Actor != actor || actor == "" || plan.Revision != w.input["revision"] || plan.Changes == nil || len(plan.Changes) != len(w.values) || body == nil {
		return invalid
	}
	values := make(map[string]any, len(plan.Changes))
	for _, change := range plan.Changes {
		expected, ok := w.values[change.Path]
		if !ok {
			return invalid
		}
		if _, duplicate := values[change.Path]; duplicate {
			return invalid
		}
		var value any
		if expected == nil {
			if change.Op != "unset" || change.Value != nil {
				return invalid
			}
		} else if change.Op != "set" || json.Unmarshal(change.Value, &value) != nil || !reflect.DeepEqual(value, expected) {
			return invalid
		}
		values[change.Path] = value
	}
	var reply struct {
		Data struct {
			Settings map[string]any `json:"settings"`
			Change   settingsChange `json:"change"`
		} `json:"data"`
	}
	if json.Unmarshal([]byte(*body), &reply) != nil || !reflect.DeepEqual(reply.Data.Change, w.change(w.unchanged)) {
		return invalid
	}
	config, ok := reply.Data.Settings["configuration"].(map[string]any)
	if !ok || config["revision"] != w.state.revision || config["canConfigure"] != true {
		return invalid
	}
	next, err := w.service.change(ctx, w.state, plan.Revision, actor, values)
	if err != nil {
		return err
	}
	config["revision"] = next.revision
	out, err := json.Marshal(reply)
	if err != nil {
		return err
	}
	*body = string(out)
	return nil
}
