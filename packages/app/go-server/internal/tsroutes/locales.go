package tsroutes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"

	"nocobase.local/server/internal/notification"
	"nocobase.local/server/internal/script"
)

type localeNamespace struct {
	Name      string                     `json:"name"`
	Locales   []string                   `json:"locales"`
	Resources map[string]json.RawMessage `json:"resources,omitempty"`
	program   script.Program
}

type localeCatalog struct {
	Application string            `json:"application"`
	Namespaces  []localeNamespace `json:"namespaces"`
	index       json.RawMessage
}

// ConnectLocales shares public resources, never the provider instances or their host bindings.
func ConnectLocales(path string, plugins []*Prepared, notices *notification.Service) error {
	needed := slices.ContainsFunc(plugins, func(p *Prepared) bool { return p.services.translations })
	if !needed && notices == nil {
		return nil
	}
	var catalog localeCatalog
	data, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(data, &catalog); err != nil {
			return fmt.Errorf("read server locales: %w", err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if notices != nil {
		if err := notices.LoadChannelLabels(catalog.Application, func(name string) map[string]json.RawMessage {
			for _, ns := range catalog.Namespaces {
				if ns.Name == name {
					return ns.Resources
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if !needed {
		return nil
	}
	for _, p := range plugins {
		s := p.services
		if !s.translations {
			continue
		}
		s.catalog = &catalog
		if s.namespace == nil {
			continue
		}
		if p.owner == catalog.Application || p.owner == "@nocobase/i18n" || p.owner == "@nocobase/i18n/application" {
			return fmt.Errorf("reserved locale namespace %q", p.owner)
		}
		if !slices.ContainsFunc(catalog.Namespaces, func(n localeNamespace) bool { return n.Name == p.owner }) {
			catalog.Namespaces = append(catalog.Namespaces, *s.namespace)
		}
	}
	index := make([]localeNamespace, len(catalog.Namespaces))
	for i, ns := range catalog.Namespaces {
		index[i] = localeNamespace{Name: ns.Name, Locales: ns.Locales}
	}
	catalog.index, err = json.Marshal(localeCatalog{Application: catalog.Application, Namespaces: index})
	return err
}

func (s *serviceRuntime) localeCall(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
	if method == "i18n.catalog" {
		if s.catalog == nil {
			return json.RawMessage(`null`), nil
		}
		return s.catalog.index, nil
	}
	var request struct{ Name, Locale string }
	if method != "i18n.load" || s.catalog == nil || json.Unmarshal(payload, &request) != nil {
		return nil, errors.New("invalid locale request")
	}
	for _, ns := range s.catalog.Namespaces {
		if ns.Name != request.Name || !slices.Contains(ns.Locales, request.Locale) {
			continue
		}
		if resource := ns.Resources[request.Locale]; resource != nil {
			return resource, nil
		}
		if ns.program != nil {
			input, err := json.Marshal(map[string]string{"localeResource": request.Locale})
			if err != nil {
				return nil, err
			}
			out, err := ns.program.Call(ctx, input)
			if err != nil {
				return nil, err
			}
			return serviceResult(out)
		}
	}
	return nil, errors.New("unknown locale resource")
}
