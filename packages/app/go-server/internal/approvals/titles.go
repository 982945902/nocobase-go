package approvals

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	templateToken     = regexp.MustCompile(`\{\{\s*([^}]*?)\s*\}\}`)
	businessReference = regexp.MustCompile(`^(?:[A-Za-z][A-Za-z0-9_-]*:){1,2}[0-9]+$`)
)

func (m workflow) shared(name string) bool {
	column := asObject(asObject(m.Permissions["fields"])[name])
	if m.field(name) == nil {
		return false
	}
	for _, key := range []string{"start", "resubmit"} {
		if access := asString(column[key]); access == "" || access == "hide" {
			return false
		}
	}
	for key, step := range m.Places {
		if step.Type == "approve" || step.Type == "handle" || step.Type == "cc" {
			if access := asString(column[key]); access == "" || access == "hide" {
				return false
			}
		}
	}
	return true
}

func (m workflow) safeTemplate(input string, title bool) bool {
	for _, item := range templateToken.FindAllStringSubmatch(input, -1) {
		name := item[1]
		if title && name == "applicant.nickname" {
			continue
		}
		if !m.shared(name) {
			return false
		}
	}
	return true
}

func (m workflow) renderTitle(template, key string, values, who object, documentID int64, locale string) string {
	fallback := asString(m.card(key, locale)["name"]) + " #" + id(documentID)
	if !m.safeTemplate(template, true) {
		return fallback
	}
	texts := m.texts(locale)
	title := strings.TrimSpace(templateToken.ReplaceAllStringFunc(template, func(token string) string {
		field := templateToken.FindStringSubmatch(token)[1]
		if field == "applicant.nickname" {
			return asString(who["nickname"])
		}
		value := values[field]
		if str, ok := value.(string); ok {
			if label := texts["option."+field+"."+str]; label != "" {
				return label
			}
		}
		return printable(value)
	}))
	if title == "" {
		return fallback
	}
	return title
}

func printable(value any) string {
	switch item := value.(type) {
	case nil:
		return ""
	case object:
		return jsonText(item)
	case []any:
		var out []string
		for _, element := range item {
			out = append(out, printable(element))
		}
		return strings.Join(out, ", ")
	default:
		return fmt.Sprint(item)
	}
}

func (m workflow) templateReference(values object) string {
	return templateToken.ReplaceAllStringFunc(asString(m.Approval["refKey"]), func(token string) string {
		return printable(values[templateToken.FindStringSubmatch(token)[1]])
	})
}

func (m workflow) visibleReference(doc document) any {
	if !doc.Ref.Valid {
		return nil
	}
	ref := doc.Ref.String
	if template := asString(m.Approval["refKey"]); template != "" {
		if m.safeTemplate(template, false) && m.templateReference(doc.Values) == ref {
			return ref
		}
		return nil
	}
	if !businessReference.MatchString(ref) {
		return nil
	}
	segments := strings.Split(ref, ":")
	for field, value := range doc.Values {
		if text, ok := value.(string); ok && !m.shared(field) {
			if text == ref {
				return nil
			}
			for _, segment := range segments {
				if text == segment {
					return nil
				}
			}
		}
	}
	return ref
}

func nameForDocument(model workflow, doc document, who, values object, locale string) string {
	templates := asObject(model.Approval["localizedTitles"])
	if title := asString(templates[locale]); title != "" {
		if doc.Status != "draft" && model.safeTemplate(title, true) && doc.LocalizedTitles[locale] != "" {
			return doc.LocalizedTitles[locale]
		}
		return model.renderTitle(title, doc.Key, values, who, doc.ID, locale)
	}
	title := asString(model.Approval["title"])
	if doc.Status != "draft" && model.safeTemplate(title, true) && doc.Title != "" {
		return doc.Title
	}
	return model.renderTitle(title, doc.Key, values, who, doc.ID, locale)
}
