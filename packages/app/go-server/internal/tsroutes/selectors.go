package tsroutes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/repoinput"
	"nocobase.local/server/internal/script"
)

type selectorDefinition struct {
	Key         string
	Title       authorization.Label
	Personal    bool
	Collections []string
}

type collectionDefinition struct {
	Name    string
	Title   authorization.Label
	Actions []string
}

func databaseOperation(action string) bool {
	return action == "read" || action == "create" || action == "update" || action == "delete"
}

func (s *serviceRuntime) registerAuthorization(ctx context.Context, spec manifest) error {
	b := s.options.Authorization
	sections := catalogHeadings(spec.Headings.Sections)
	if b.Knowledge {
		for i, section := range sections {
			if section.Name == "kb" && section.Parent == "business" {
				sections[i].Extend = true
			}
		}
	}
	if err := b.Service.RegisterCatalogHeadings(sections, catalogHeadings(spec.Headings.Groups)); err != nil {
		return err
	}
	for _, item := range spec.Collections {
		if !slices.Contains(b.Collections, item.Name) || b.Catalog == nil {
			return fmt.Errorf("unauthorized collection %q", item.Name)
		}
		if _, ok := b.Catalog.Lookup(item.Name); !ok {
			return fmt.Errorf("missing collection %q", item.Name)
		}
		for _, action := range item.Actions {
			if !databaseOperation(action) {
				return fmt.Errorf("unauthorized collection action %q", action)
			}
			check := authorization.Check{Resource: authorization.Resource{Type: "database.collection", ID: item.Name}, Action: action}
			if err := b.Service.Register(check, authorization.ActionOptions{ResourceTitle: item.Title}); err != nil {
				return err
			}
		}
	}
	if len(spec.Records) > 0 {
		if b.Catalog == nil || b.SelectorQuery == nil || s.selectorHost == nil {
			return errors.New("record selectors are not granted")
		}
		s.selectorSpec = spec.Records
		if _, err := s.selectorInstance(ctx); err != nil {
			return err
		}
		for _, selector := range spec.Records {
			if !slices.Contains(b.Selectors, selector.Key) || len(selector.Collections) == 0 {
				return fmt.Errorf("unauthorized selector %q", selector.Key)
			}
			for _, name := range selector.Collections {
				if !slices.Contains(b.Collections, name) {
					return fmt.Errorf("unauthorized selector collection %q", name)
				}
			}
			if err := b.Service.RegisterCollectionSelector(selector.Key, selector.Title, selector.Collections, selector.Personal, b.resolver(s.invokeSelector, selector)); err != nil {
				return err
			}
		}
	}
	return b.register(spec.Resources)
}

func (b *AuthorizationBinding) selectorCall(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
	switch method {
	case "tsquery.execute":
		value, err := b.SelectorQuery.Execute(ctx, payload)
		if err != nil {
			return nil, err
		}
		return json.Marshal(value)
	case "repository.execute":
		var call repositoryCall
		if err := json.Unmarshal(payload, &call); err != nil {
			return nil, err
		}
		if !slices.Contains(b.Collections, call.Table) || call.Action != repoinput.FindMany || !call.projection([]string{"id"}, nil) {
			return nil, errors.New("invalid selector projection")
		}
		return b.runRepository(ctx, call)
	default:
		return nil, errors.New("unsupported record selector host method")
	}
}

// Authorization can run inside a provider host call, so selectors use a separate VM.
func (s *serviceRuntime) selectorInstance(ctx context.Context) (script.Instance, error) {
	s.selectorMu.Lock()
	defer s.selectorMu.Unlock()
	if s.lifetime.Err() != nil {
		return nil, script.ErrClosed
	}
	if s.selectors != nil {
		return s.selectors, nil
	}
	instance, err := s.selectorHost.InstantiateWithHost(script.Maintenance(ctx), func(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
		if method == "i18n.catalog" || method == "i18n.load" {
			return s.localeCall(ctx, method, payload)
		}
		return s.options.Authorization.selectorCall(ctx, method, payload)
	})
	if err != nil {
		return nil, err
	}
	input, err := json.Marshal(map[string]any{"lifecycle": "selectors", "application": s.options.application(), "config": s.options.Config})
	if err == nil {
		var raw json.RawMessage
		raw, err = invokeService(script.Maintenance(ctx), instance, input)
		if err == nil {
			var records []selectorDefinition
			if json.Unmarshal(raw, &records) != nil || !reflect.DeepEqual(records, s.selectorSpec) {
				err = errors.New("record selectors changed during registration")
			}
		}
	}
	if err != nil {
		return nil, errors.Join(err, instance.Close())
	}
	s.selectors = instance
	return instance, nil
}

type selectorUseKey struct{}

type selectorUse struct {
	instance script.Instance
	err      error
}

func (s *serviceRuntime) invokeSelector(ctx context.Context, input json.RawMessage) (json.RawMessage, error) {
	use, _ := ctx.Value(selectorUseKey{}).(*selectorUse)
	var instance script.Instance
	if use != nil {
		if use.err != nil {
			return nil, use.err
		}
		instance = use.instance
	}
	if instance == nil {
		selected, err := s.selectorInstance(ctx)
		if err != nil {
			return nil, err
		}
		instance = selected
		if use != nil {
			use.instance = selected
		}
	}
	out, err := invokeService(script.CooperativeCancellation(ctx), instance, input)
	if errors.Is(err, script.ErrPoisoned) || errors.Is(err, script.ErrClosed) {
		if use != nil {
			use.err = err
		}
		s.selectorMu.Lock()
		if s.selectors == instance {
			s.selectors = nil
			_ = instance.Close()
		}
		s.selectorMu.Unlock()
	}
	return out, err
}

func (b *AuthorizationBinding) resolver(invoke invokeScript, definition selectorDefinition) authorization.RecordSelector {
	return func(ctx context.Context, principal authorization.Principal, scope authorization.DataScope, params json.RawMessage) (authorization.RecordLimit, error) {
		name := scope.Collection
		var limit authorization.RecordLimit
		target, ok := b.Catalog.Lookup(name)
		if !ok || len(target.PrimaryKey) != 1 || !slices.Contains(definition.Collections, name) {
			return limit, errors.New("unsupported record selector target")
		}
		data := map[string]any{"principal": principal, "collection": name, "action": scope.Operation}
		if len(params) > 0 {
			data["params"] = params
		}
		input, err := json.Marshal(map[string]any{"selector": map[string]any{"key": definition.Key, "context": data}})
		if err != nil {
			return limit, err
		}
		frame, _ := ctx.Value(frameKey{}).(*permissionFrame)
		if frame != nil && frame.selectors != nil {
			if cached, ok := frame.selectors[string(input)]; ok {
				return cached, nil
			}
		}
		raw, err := invoke(ctx, input)
		if err != nil {
			return limit, err
		}
		if string(raw) == "true" || string(raw) == "false" {
			limit.All = string(raw) == "true"
			return limit, nil
		}
		var filter repoinput.Object
		if json.Unmarshal(raw, &filter) != nil || filter == nil {
			return limit, errors.New("invalid selector filter")
		}
		root, err := authorization.RecordFilterRoot(target, filter)
		if err != nil {
			return limit, err
		}
		filter = repoinput.Object{"kind": "filter", "version": 1, "root": root}
		key := target.PrimaryKey[0]
		req, err := repoinput.Normalize(repoinput.FindMany, repoinput.Object{"filter": filter, "select": repoinput.Object{"kind": "select", "version": 1, "root": repoinput.Object{"kind": "selection", "fields": []string{key}}}}, target.Input(), nil)
		if err != nil {
			return limit, err
		}
		err = target.Stream(ctx, req, func(row repoinput.Object) error {
			if row[key] == nil {
				return errors.New("missing selector primary key")
			}
			limit.IDs = append(limit.IDs, fmt.Sprint(row[key]))
			return nil
		})
		if err == nil && frame != nil && frame.selectors != nil {
			frame.selectors[string(input)] = limit
		}
		return limit, err
	}
}
