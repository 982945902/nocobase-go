package organization

import (
	_ "embed"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"

	"golang.org/x/text/language"
	"nocobase.local/server/internal/apierror"
	requestlocales "nocobase.local/server/internal/locales"
)

//go:embed locales.json
var localeData []byte

type positionLabels struct{ head, member string }
type messages struct {
	Head, Member                                                           string
	Join                                                                   [4]string
	Leave, Main, BecomeHead, LeaveHead, HeadReplaced, NoHead, NoDepartment string
	FromNone, TransferEnd, TransferKeep, Skipped                           string
}

var locales = loadLocales()

func loadLocales() map[string]messages {
	var result map[string]messages
	if err := json.Unmarshal(localeData, &result); err != nil {
		panic(err)
	}
	return result
}

var localeTags = []language.Tag{language.AmericanEnglish, language.SimplifiedChinese, language.TraditionalChinese, language.Japanese, language.Spanish, language.BrazilianPortuguese, language.French, language.German, language.Vietnamese, language.Indonesian, language.Korean, language.Russian}
var localeNames = []string{"en-US", "zh-CN", "zh-TW", "ja-JP", "es-ES", "pt-BR", "fr-FR", "de-DE", "vi-VN", "id-ID", "ko-KR", "ru-RU"}
var localeMatcher = language.NewMatcher(localeTags)

func localeFor(r *http.Request) messages {
	requested := requestlocales.FromContext(r.Context())
	if requested == "" {
		requested = r.Header.Get("X-Locale")
		if requested == "" {
			requested = r.Header.Get("Accept-Language")
		}
	}
	_, index := language.MatchStrings(localeMatcher, requested)
	return locales[localeNames[index]]
}
func render(pattern string, pairs ...string) string {
	return strings.NewReplacer(pairs...).Replace(pattern)
}

func (d *directory) currentHeads() map[string]string {
	result := map[string]string{}
	for id, dep := range d.departments {
		if head := d.head(id); dep.Status == "active" && head != "" {
			result[id] = head
		}
	}
	return result
}

func (c *change) headWarnings(before map[string]string, changedUsers []string, locale messages) ([]string, error) {
	warnings := []string{}
	var replaced []string
	for id, head := range before {
		if current := c.head(id); current != "" && current != head && !slices.Contains(changedUsers, head) {
			replaced = append(replaced, head)
		}
	}
	people, err := c.users(replaced)
	if err != nil {
		return nil, err
	}
	for _, id := range slices.Sorted(maps.Keys(before)) {
		head := before[id]
		current := c.head(id)
		dep := c.departments[id]
		if current == head {
			continue
		}
		if current == "" {
			warnings = append(warnings, render(locale.NoHead, "{department}", dep.Name))
			continue
		}
		if !slices.Contains(changedUsers, head) {
			name := head
			if p, ok := people[head]; ok {
				name = p.Nickname
			}
			warnings = append(warnings, render(locale.HeadReplaced, "{department}", dep.Name, "{person}", name))
		}
	}
	return warnings, nil
}

type membershipInput struct {
	DepartmentID string `json:"departmentId"`
	Main         *bool  `json:"isMain"`
	Head         *bool  `json:"isHead"`
}

func (m *membershipInput) UnmarshalJSON(raw []byte) error {
	type plain membershipInput
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	return decoder.Decode((*plain)(m))
}

func (s *Service) replaceMemberships(r *http.Request) (envelope, error) {
	var input struct {
		Rows   []membershipInput
		DryRun optionalBool
	}
	if err := decodeWriteBody(r, map[string]any{"rows": &input.Rows, "dryRun": &input.DryRun}); err != nil {
		return envelope{}, err
	}
	if input.Rows == nil || len(input.Rows) > 200 {
		return envelope{}, invalid("rows", "Expected an array of at most 200 departments.")
	}
	ids := map[string]bool{}
	main := ""
	primaries := 0
	for _, row := range input.Rows {
		if !validUUID(row.DepartmentID) || row.Main == nil || row.Head == nil {
			return envelope{}, invalid("rows", "Each department needs a UUID, isMain and isHead.")
		}
		ids[row.DepartmentID] = true
		if *row.Main {
			main = row.DepartmentID
			primaries++
		}
	}
	if len(ids) != len(input.Rows) {
		return envelope{}, apierror.InvalidInput([]apierror.InputIssue{{Path: []any{"rows"}, Code: "custom", Message: "Each department may appear only once."}})
	}
	user := r.PathValue("userId")
	locale := localeFor(r)
	return s.liveWrite(r, input.DryRun.value, func(c *change) (any, error) {
		people, err := c.users([]string{user})
		if err != nil {
			return nil, err
		}
		p, err := requirePerson(people, user)
		if err != nil {
			return nil, err
		}
		for _, row := range input.Rows {
			if _, err = c.department(row.DepartmentID, true); err != nil {
				return nil, err
			}
		}
		if len(input.Rows) > 0 && primaries != 1 {
			return nil, failure(apierror.InvalidArgument, "PRIMARY_REQUIRED", "Choose exactly one primary department.")
		}
		before := c.memberships(user)
		oldFlags := c.membershipFlags(user)
		heads := c.currentHeads()
		for _, row := range input.Rows {
			id := row.DepartmentID
			flags, existing := oldFlags[id]
			if !existing {
				if _, err = c.add(id, user); err != nil {
					return nil, err
				}
			}
			if flags.Head != *row.Head {
				if err = c.setHead(id, user, *row.Head); err != nil {
					return nil, err
				}
			}
		}
		if main != "" {
			if err = c.setMain(main, user); err != nil {
				return nil, err
			}
		}
		for _, item := range before {
			if !ids[item.ID] {
				if err = c.remove(item.ID, user); err != nil {
					return nil, err
				}
			}
		}
		after := c.memberships(user)
		changes := []string{}
		for _, item := range after {
			path := strings.Join(item.Path, " / ")
			old, exists := oldFlags[item.ID]
			if !exists {
				kind := 0
				if item.Main {
					kind++
				}
				if item.Head {
					kind += 2
				}
				changes = append(changes, render(locale.Join[kind], "{path}", path))
				continue
			}
			if item.Main && !old.Main {
				changes = append(changes, render(locale.Main, "{path}", path))
			}
			if item.Head != old.Head {
				pattern := locale.BecomeHead
				if !item.Head {
					pattern = locale.LeaveHead
				}
				changes = append(changes, render(pattern, "{path}", path))
			}
		}
		for _, item := range before {
			if !ids[item.ID] {
				changes = append(changes, render(locale.Leave, "{path}", strings.Join(item.Path, " / ")))
			}
		}
		warnings := []string{}
		if len(before) > 0 && len(after) == 0 {
			warnings = append(warnings, render(locale.NoDepartment, "{person}", p.Nickname))
		}
		headWarnings, err := c.headWarnings(heads, []string{user}, locale)
		if err != nil {
			return nil, err
		}
		return object{"departments": after, "changes": changes, "warnings": append(warnings, headWarnings...)}, nil
	})
}

func (s *Service) transferMembers(r *http.Request) (envelope, error) {
	var input struct {
		UserIDs                    []string
		DepartmentID, PreviousMain string
		DryRun                     optionalBool
	}
	if err := decodeWriteBody(r, map[string]any{
		"userIds": &input.UserIDs, "departmentId": &input.DepartmentID, "previousMain": &input.PreviousMain, "dryRun": &input.DryRun,
	}); err != nil {
		return envelope{}, err
	}
	if err := checkUserIDs(input.UserIDs); err != nil {
		return envelope{}, err
	}
	if !validUUID(input.DepartmentID) {
		return envelope{}, invalid("departmentId", "Expected a UUID.")
	}
	if input.PreviousMain != "end" && input.PreviousMain != "keep" {
		return envelope{}, invalid("previousMain", "Expected end or keep.")
	}
	locale := localeFor(r)
	return s.liveWrite(r, input.DryRun.value, func(c *change) (any, error) {
		dep, err := c.department(input.DepartmentID, false)
		if err != nil {
			return nil, err
		}
		people, err := c.users(input.UserIDs)
		if err != nil {
			return nil, err
		}
		if err = requirePeople(people, input.UserIDs); err != nil {
			return nil, err
		}
		if _, err = c.department(dep.ID, true); err != nil {
			return nil, err
		}
		heads := c.currentHeads()
		done, skipped, changes := []string{}, []string{}, []string{}
		for _, user := range unique(input.UserIDs) {
			from := c.primary(user)
			person := people[user].Nickname
			if from == dep.ID {
				skipped = append(skipped, user)
				changes = append(changes, render(locale.Skipped, "{person}", person))
				continue
			}
			if _, err = c.add(dep.ID, user); err != nil {
				return nil, err
			}
			if err = c.setMain(dep.ID, user); err != nil {
				return nil, err
			}
			pattern := locale.FromNone
			if from != "" {
				pattern = locale.TransferKeep
				if input.PreviousMain == "end" {
					pattern = locale.TransferEnd
					if err = c.remove(from, user); err != nil {
						return nil, err
					}
				}
			}
			done = append(done, user)
			changes = append(changes, render(pattern, "{person}", person, "{from}", c.departments[from].Name, "{to}", dep.Name))
		}
		warnings, err := c.headWarnings(heads, input.UserIDs, locale)
		if err != nil {
			return nil, err
		}
		return object{"done": done, "skipped": skipped, "changes": changes, "warnings": warnings}, nil
	})
}
