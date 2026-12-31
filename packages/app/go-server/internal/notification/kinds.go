package notification

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"nocobase.local/server/internal/apierror"
)

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func kindNotFound() error {
	return problem(apierror.NotFoundStatus, "NOTIFICATION_KIND_NOT_FOUND", "The notification kind was not found.")
}

func kindText(value any) string {
	switch localized := value.(type) {
	case localizedText:
		return localized.DefaultValue
	case map[string]any:
		return text(localized["defaultValue"])
	default:
		return text(value)
	}
}

func (s *Service) kindPolicies(k Kind, configured map[string]Channel) map[string]string {
	if !k.ConfiguredSenderChannels {
		return k.Channels
	}
	policies := make(map[string]string)
	for _, channel := range configured {
		if channel.Enabled {
			policies[s.registry.family(channel.Type)] = "sender"
		}
	}
	return policies
}

func (k Kind) policyTypes(policies map[string]string) []string {
	if len(k.PolicyOrder) != 0 {
		return k.PolicyOrder
	}
	return keys(policies)
}

func (s *Service) kindView(ctx context.Context, data storedSettings, k Kind, filter string) (map[string]any, error) {
	channels := []map[string]any{}
	policies := []map[string]any{}
	configured := s.channels(data)
	channelPolicies := s.kindPolicies(k, configured)
	for _, family := range k.policyTypes(channelPolicies) {
		if filter != "" && filter != family {
			continue
		}
		policy := channelPolicies[family]
		policies = append(policies, map[string]any{"type": family, "policy": policy, "adjustable": policy == "on" || policy == "off"})
	}
	for _, name := range keys(configured) {
		c := configured[name]
		family := s.registry.family(c.Type)
		if s.registry.transport(c.Type) == nil || channelPolicies[family] == "" || (filter != "" && filter != family) {
			continue
		}
		channel := map[string]any{"name": name, "type": c.Type, "configured": true, "enabled": c.Enabled}
		if label := s.registry.metadata(c.Type)["typeLabel"]; label != nil {
			channel["typeLabel"] = label
		}
		channels = append(channels, channel)
	}
	locales := k.Locales
	if len(locales) == 0 {
		available := map[string]bool{}
		for _, templates := range k.Templates {
			for locale := range templates {
				available[locale] = true
			}
		}
		locales = keys(available)
	}
	variables := k.VariableMetadata
	if variables == nil {
		variables = make([]map[string]any, 0, len(k.Variables))
		for _, name := range keys(k.Variables) {
			variables = append(variables, map[string]any{"name": name, "description": name})
		}
	}
	view := map[string]any{
		"id": k.ID, "contributor": k.Contributor, "category": k.Category, "categoryKey": k.CategoryKey,
		"name": k.Name, "trigger": "", "recipients": "", "businessRule": "", "localeMode": "separate",
		"languagePolicy": "Uses the recipient language when available.", "locales": locales,
		"variables": variables, "channels": channels, "policies": policies,
	}
	for key, value := range map[string]any{
		"contributorLabel": k.ContributorLabel, "trigger": k.Trigger, "recipients": k.Recipients,
		"businessRule": k.BusinessRule, "languagePolicy": k.LanguagePolicy,
	} {
		if value != nil {
			view[key] = value
		}
	}
	if k.LocaleMode != "" {
		view["localeMode"] = k.LocaleMode
	}
	if k.ConfiguredSenderChannels {
		if len(channelPolicies) == 0 {
			delete(view, "policies")
		} else {
			view["templateByChannel"] = true
		}
	} else if k.TemplateByChannel || len(k.Templates) > 1 {
		view["templateByChannel"] = true
	}
	if k.ID == invitationKind && k.Contributor == invitationContributor {
		channel, err := s.invitationChannelView(ctx, data, configured)
		if err != nil {
			return nil, err
		}
		view["channels"] = []map[string]any{channel}
		delete(view, "policies")
	}
	return view, nil
}

func (s *Service) listKindsRoute(w http.ResponseWriter, r request) error {
	data, _, err := s.settings(r.Context())
	if err != nil {
		return err
	}
	rows, err := s.db.QueryContext(r.Context(), `SELECT "kind",COUNT(*) FROM "notification_dispatches" WHERE "kind" IS NOT NULL AND "created_at">=? GROUP BY "kind"`, s.dbTime(time.Now().Add(-7*24*time.Hour)))
	if err != nil {
		return err
	}
	defer rows.Close()
	counts := map[string]int{}
	for rows.Next() {
		var id string
		var n int
		if err = rows.Scan(&id, &n); err != nil {
			return err
		}
		counts[id] = n
	}
	if err = rows.Err(); err != nil {
		return err
	}
	result := []map[string]any{}
	q := r.URL.Query()
	for _, k := range s.registry.allKinds() {
		if category := q.Get("category"); category != "" && category != k.CategoryKey && category != kindText(k.Category) {
			continue
		}
		if search := q.Get("search"); search != "" {
			terms := []string{k.ID, k.Contributor, kindText(k.Name), kindText(k.Category), kindText(k.Trigger), kindText(k.Recipients), kindText(k.ContributorLabel)}
			if !strings.Contains(strings.ToLower(strings.Join(terms, " ")), strings.ToLower(search)) {
				continue
			}
		}
		view, err := s.kindView(r.Context(), data, k, "")
		if err != nil {
			return err
		}
		if ch := q.Get("channel"); ch != "" {
			match := false
			policies, _ := view["policies"].([]map[string]any)
			for _, policy := range policies {
				match = match || policy["type"] == ch
			}
			for _, c := range view["channels"].([]map[string]any) {
				match = match || c["name"] == ch || c["type"] == ch
			}
			if !match {
				continue
			}
		}
		view["sentLast7Days"] = counts[k.ID]
		result = append(result, view)
	}
	return respond(w, 200, result, map[string]any{"total": len(result)})
}

func (s *Service) getKindRoute(w http.ResponseWriter, r request) error {
	k, ok := s.registry.kind(r.PathValue("kindId"))
	if !ok {
		return kindNotFound()
	}
	family := r.URL.Query().Get("channelType")
	data, _, err := s.settings(r.Context())
	if err != nil {
		return err
	}
	if family != "" && s.kindPolicies(k, s.channels(data))[family] == "" {
		return kindNotFound()
	}
	view, err := s.kindView(r.Context(), data, k, family)
	if err != nil {
		return err
	}
	return respond(w, 200, view, nil)
}

var placeholder = regexp.MustCompile(`\{\{\s*([\w.]+)\s*\}\}`)

func renderTemplate(value string, variables map[string]any) string {
	return placeholder.ReplaceAllStringFunc(value, func(token string) string {
		key := placeholder.FindStringSubmatch(token)[1]
		if v, ok := variables[key]; ok {
			return fmt.Sprint(v)
		}
		return token
	})
}

func (s *Service) kindTemplateChannel(data storedSettings, k Kind, requested string) (string, error) {
	policies := s.kindPolicies(k, s.channels(data))
	if requested == "" {
		if len(policies) == 0 {
			return "in-app", nil
		}
		return k.policyTypes(policies)[0], nil
	}
	if policies[requested] == "" {
		return "", kindNotFound()
	}
	return requested, nil
}

func (s *Service) edition(data storedSettings, k Kind, family, locale string) (string, map[string]string, map[string]string, int) {
	defaults := map[string]string{"title": "", "body": ""}
	effective := locale
	byLocale := k.Templates[family]
	if byLocale == nil && k.ConfiguredSenderChannels {
		byLocale = k.Templates["in-app"]
	}
	base := byLocale[locale]
	if base == nil {
		effective = s.options.DefaultLocale
		base = byLocale[effective]
	}
	if base == nil && len(byLocale) > 0 {
		effective = keys(byLocale)[0]
		base = byLocale[effective]
	}
	for field, value := range base {
		defaults[field] = value
	}
	stored := data.Templates[k.ID][family][locale]
	revision, _ := strconv.Atoi(stored["revision"])
	overrides := map[string]string{}
	for _, field := range []string{"title", "body"} {
		if value := stored[field]; value != "" {
			overrides[field] = value
		}
	}
	return effective, defaults, overrides, revision
}

func templateFields(k Kind, values map[string]string, draft bool) error {
	for field, value := range values {
		limit := 2000
		if field == "body" {
			limit = 16000
		} else if field != "title" {
			return invalidTemplate()
		}
		if utf8.RuneCountInString(value) > limit || (!draft && strings.TrimSpace(value) == "") {
			return invalidTemplate()
		}
		if k.Template != nil {
			continue
		}
		for _, m := range placeholder.FindAllStringSubmatch(value, -1) {
			if _, ok := k.Variables[m[1]]; !ok {
				return invalidTemplate()
			}
		}
	}
	return nil
}

func invalidTemplate() error {
	return problem(apierror.InvalidArgument, "INVALID_TEMPLATE", "The notification template is invalid.")
}

func (s *Service) previewRoute(w http.ResponseWriter, r request) error {
	var body struct {
		Locale  string            `json:"locale"`
		Channel string            `json:"channelType"`
		Draft   map[string]string `json:"draft"`
	}
	if err := input(w, r, &body); err != nil {
		return err
	}
	if err := s.allow(w, r, "kindPreview"); err != nil {
		return err
	}
	k, ok := s.registry.kind(r.PathValue("kindId"))
	if !ok {
		return kindNotFound()
	}
	if body.Locale == "" || len(body.Locale) > 50 {
		return invalidTemplate()
	}
	if err := templateFields(k, body.Draft, true); err != nil {
		return err
	}
	data, _, err := s.settings(r.Context())
	if err != nil {
		return err
	}
	family, err := s.kindTemplateChannel(data, k, body.Channel)
	if err != nil {
		return err
	}
	if k.Template != nil {
		request := TemplateRequest{ID: k.ID, Locale: body.Locale, ChannelType: body.Channel}
		if body.Draft != nil {
			request.Draft = &body.Draft
		}
		result, err := k.Template(r.Context(), request)
		if err != nil {
			return err
		}
		if result.Status == "invalid" {
			return invalidTemplate()
		}
		if result.Preview == nil {
			return kindNotFound()
		}
		return respond(w, 200, result.Preview, nil)
	}
	locale, defaults, overrides, revision := s.edition(data, k, family, body.Locale)
	definition := map[string]string{}
	content := map[string]string{}
	for field, base := range defaults {
		value := overrides[field]
		if body.Draft != nil {
			value = body.Draft[field]
		}
		if value == "" {
			value = base
		}
		definition[field] = value
		content[field] = renderTemplate(value, k.Variables)
	}
	return respond(w, 200, map[string]any{"synthetic": true, "channelType": family, "requestedLocale": body.Locale, "effectiveLocale": locale, "content": content, "definition": definition, "edition": map[string]any{"defaults": defaults, "overrides": overrides, "revision": revision}}, nil)
}

func (s *Service) updateTemplateRoute(w http.ResponseWriter, r request) error {
	var body struct {
		Locale    string            `json:"locale"`
		Channel   string            `json:"channelType"`
		Revision  *int              `json:"revision"`
		Overrides map[string]string `json:"overrides"`
	}
	if err := input(w, r, &body); err != nil {
		return err
	}
	k, ok := s.registry.kind(r.PathValue("kindId"))
	if !ok {
		return kindNotFound()
	}
	locale := strings.TrimSpace(body.Locale)
	if locale == "" || len(locale) > 50 || body.Revision == nil || *body.Revision < 0 || body.Overrides == nil {
		return invalidTemplate()
	}
	for field, value := range body.Overrides {
		body.Overrides[field] = strings.TrimSpace(value)
	}
	if err := templateFields(k, body.Overrides, false); err != nil {
		return err
	}
	if k.Template != nil {
		if body.Channel != "" && k.Channels[body.Channel] == "" {
			return kindNotFound()
		}
		result, err := k.Template(r.Context(), TemplateRequest{ID: k.ID, Locale: locale, ChannelType: body.Channel, Overrides: &body.Overrides, Revision: *body.Revision, Actor: r.userID})
		if err != nil {
			return err
		}
		switch result.Status {
		case "saved":
			return respond(w, 200, true, nil)
		case "conflict":
			return problem(apierror.Aborted, "TEMPLATE_CHANGED", "The notification template changed since it was read.")
		case "unavailable":
			return kindNotFound()
		default:
			return invalidTemplate()
		}
	}
	for {
		_, revision, err := s.settings(r.Context())
		if err != nil {
			return err
		}
		err = s.updateSettings(r.Context(), revision, r.userID, func(data *storedSettings) error {
			family, err := s.kindTemplateChannel(*data, k, body.Channel)
			if err != nil {
				return err
			}
			_, _, _, previous := s.edition(*data, k, family, locale)
			if previous != *body.Revision {
				return problem(apierror.Aborted, "TEMPLATE_CHANGED", "The notification template changed since it was read.")
			}
			if data.Templates[k.ID] == nil {
				data.Templates[k.ID] = map[string]map[string]map[string]string{}
			}
			if data.Templates[k.ID][family] == nil {
				data.Templates[k.ID][family] = map[string]map[string]string{}
			}
			values := map[string]string{"revision": strconv.Itoa(previous + 1)}
			for field, value := range body.Overrides {
				values[field] = value
			}
			data.Templates[k.ID][family][locale] = values
			return nil
		})
		if err == nil {
			return respond(w, 200, true, nil)
		}
		if !isStoreConflict(err) {
			return err
		}
	}
}
