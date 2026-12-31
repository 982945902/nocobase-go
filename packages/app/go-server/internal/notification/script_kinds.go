package notification

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
)

type scriptKindInput struct {
	ID          string             `json:"id"`
	Locale      string             `json:"locale"`
	ChannelType string             `json:"channelType"`
	Draft       *map[string]string `json:"draft"`
	Overrides   *map[string]string `json:"overrides"`
	Revision    *int               `json:"revision"`
}

type scriptKindResult struct {
	Status string         `json:"status,omitempty"`
	Value  map[string]any `json:"value,omitempty"`
}

// ScriptKind bridges the notification registry to the settings routes. Saves use the
// authenticated host actor. The routes enforce permissions and validate inputs.
func (s *Service) ScriptKind(ctx context.Context, actor, method string, raw json.RawMessage) (any, error) {
	var input scriptKindInput
	if err := json.Unmarshal(raw, &input); err != nil {
		return nil, errors.New("invalid notification kind request")
	}
	switch method {
	case "list":
		data, _, err := s.settings(ctx)
		if err != nil {
			return nil, err
		}
		kinds := s.registry.allKinds()
		views := make([]map[string]any, 0, len(kinds))
		order := s.scriptKindChannelOrder(data)
		for _, kind := range kinds {
			view, err := s.scriptKindView(ctx, data, kind, "", order)
			if err != nil {
				return nil, err
			}
			views = append(views, view)
		}
		return views, nil
	case "get", "preview", "save":
		if method == "save" && actor == "" {
			return nil, errors.New("notification template save requires an authenticated user")
		}
		kind, ok := s.registry.kind(input.ID)
		if !ok {
			return scriptKindResult{Status: "unavailable"}, nil
		}
		if method == "save" {
			return s.scriptSaveKind(ctx, actor, kind, input)
		}
		if method == "preview" && kind.Template != nil {
			if input.ChannelType != "" && kind.Channels[input.ChannelType] == "" {
				return scriptKindResult{Status: "channel"}, nil
			}
			result, err := kind.Template(ctx, TemplateRequest{
				ID: kind.ID, Locale: input.Locale, ChannelType: input.ChannelType, Draft: input.Draft,
			})
			return scriptKindResult{Status: result.Status, Value: result.Preview}, err
		}
		data, _, err := s.settings(ctx)
		if err != nil {
			return nil, err
		}
		if method == "preview" {
			return s.scriptPreviewKind(data, kind, input), nil
		}
		if input.ChannelType != "" && s.kindPolicies(kind, s.channels(data))[input.ChannelType] == "" {
			return scriptKindResult{Status: "channel"}, nil
		}
		view, err := s.scriptKindView(ctx, data, kind, input.ChannelType, s.scriptKindChannelOrder(data))
		return scriptKindResult{Value: view}, err
	default:
		return nil, errors.New("unsupported notification kind operation")
	}
}

func (s *Service) scriptKindChannelOrder(data storedSettings) map[string]int {
	names := s.recipientChannelOrder(data)
	order := make(map[string]int, len(names))
	for i, name := range names {
		order[name] = i
	}
	return order
}

func (s *Service) scriptKindView(ctx context.Context, data storedSettings, kind Kind, channel string, order map[string]int) (map[string]any, error) {
	view, err := s.kindView(ctx, data, kind, channel)
	if err != nil {
		return nil, err
	}
	channels := view["channels"].([]map[string]any)
	slices.SortStableFunc(channels, func(a, b map[string]any) int {
		return order[text(a["name"])] - order[text(b["name"])]
	})
	return view, nil
}

func (s *Service) scriptPreviewKind(data storedSettings, kind Kind, input scriptKindInput) scriptKindResult {
	family, err := s.kindTemplateChannel(data, kind, input.ChannelType)
	if err != nil {
		return scriptKindResult{Status: "channel"}
	}
	if len(kind.Templates) == 0 {
		return scriptKindResult{Status: "unavailable"}
	}
	if input.Draft != nil && templateFields(kind, *input.Draft, true) != nil {
		return scriptKindResult{Status: "invalid"}
	}
	locale, defaults, overrides, revision := s.edition(data, kind, family, input.Locale)
	definition := make(map[string]string, len(defaults))
	content := make(map[string]string, len(defaults))
	for field, base := range defaults {
		value := overrides[field]
		if input.Draft != nil {
			value = (*input.Draft)[field]
		}
		if strings.TrimSpace(value) == "" {
			value = base
		}
		definition[field] = value
		content[field] = renderTemplate(value, kind.Variables)
	}
	return scriptKindResult{Value: map[string]any{
		"synthetic": true, "channelType": family, "requestedLocale": input.Locale, "effectiveLocale": locale,
		"content": content, "definition": definition,
		"edition": map[string]any{"revision": revision, "defaults": defaults, "overrides": overrides},
	}}
}

func (s *Service) scriptSaveKind(ctx context.Context, actor string, kind Kind, input scriptKindInput) (scriptKindResult, error) {
	if input.Overrides == nil || *input.Overrides == nil || input.Revision == nil || *input.Revision < 0 || input.Locale == "" {
		return scriptKindResult{Status: "invalid"}, nil
	}
	if err := templateFields(kind, *input.Overrides, false); err != nil {
		return scriptKindResult{Status: "invalid"}, nil
	}
	if kind.Template != nil {
		if input.ChannelType != "" && kind.Channels[input.ChannelType] == "" {
			return scriptKindResult{Status: "channel"}, nil
		}
		result, err := kind.Template(ctx, TemplateRequest{
			ID: kind.ID, Locale: input.Locale, ChannelType: input.ChannelType,
			Overrides: input.Overrides, Revision: *input.Revision, Actor: actor,
		})
		return scriptKindResult{Status: result.Status}, err
	}
	if len(kind.Templates) == 0 || kind.ID == invitationKind && kind.Contributor == invitationContributor {
		return scriptKindResult{Status: "unavailable"}, nil
	}
	if len(kind.Locales) > 0 && !slices.Contains(kind.Locales, input.Locale) {
		return scriptKindResult{Status: "invalid"}, nil
	}
	for {
		data, revision, err := s.settings(ctx)
		if err != nil {
			return scriptKindResult{}, err
		}
		family, err := s.kindTemplateChannel(data, kind, input.ChannelType)
		if err != nil {
			return scriptKindResult{Status: "channel"}, nil
		}
		previous, _ := strconv.Atoi(data.Templates[kind.ID][family][input.Locale]["revision"])
		if previous != *input.Revision {
			return scriptKindResult{Status: "conflict"}, nil
		}
		// updateSettings compares the snapshot revision before applying the edit.
		err = s.updateSettings(ctx, revision, actor, func(data *storedSettings) error {
			if data.Templates == nil {
				data.Templates = make(map[string]map[string]map[string]map[string]string)
			}
			if data.Templates[kind.ID] == nil {
				data.Templates[kind.ID] = make(map[string]map[string]map[string]string)
			}
			if data.Templates[kind.ID][family] == nil {
				data.Templates[kind.ID][family] = make(map[string]map[string]string)
			}
			values := make(map[string]string, len(*input.Overrides)+1)
			for field, value := range *input.Overrides {
				values[field] = value
			}
			values["revision"] = strconv.Itoa(previous + 1)
			data.Templates[kind.ID][family][input.Locale] = values
			return nil
		})
		if !isStoreConflict(err) {
			return scriptKindResult{Status: "saved"}, err
		}
	}
}
