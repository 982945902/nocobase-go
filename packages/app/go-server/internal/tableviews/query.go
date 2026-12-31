package tableviews

import (
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/repoinput"
)

const (
	MaxViewFilters  = 20
	MaxListFilters  = 60
	MaxViewSorts    = 5
	MaxSearchLength = 100
	MaxRelativeDays = 366
	CurrentUser     = "me"
)

var operatorsByType = map[string][]string{
	"string":     {"eq", "ne", "contains", "empty", "notEmpty"},
	"enum":       {"eq", "ne", "empty", "notEmpty"},
	"number":     {"eq", "ne", "gte", "lte", "empty", "notEmpty"},
	"date":       {"eq", "ne", "gte", "lte", "within", "empty", "notEmpty"},
	"datetime":   {"gte", "lte", "within", "empty", "notEmpty"},
	"datetimeTz": {"gte", "lte", "within", "empty", "notEmpty"},
	"user":       {"eq", "ne", "empty", "notEmpty"},
}

var allOperators = []string{"eq", "ne", "contains", "gte", "lte", "empty", "notEmpty", "within"}

type Filter struct {
	Field string `json:"field"`
	Op    string `json:"op"`
	Value any    `json:"value"`
}

type Sort struct {
	ID   string `json:"id"`
	Desc bool   `json:"desc"`
}

type ViewQuery struct {
	Filters []Filter
	Sort    []Sort
	Search  string
}

type QueryProblem struct {
	Field  string
	Reason string
}

func (p *QueryProblem) Error() string {
	switch p.Reason {
	case "duplicateSort":
		return fmt.Sprintf("Field %q is sorted more than once.", p.Field)
	case "notAllowed":
		return fmt.Sprintf("Field %q cannot be filtered or sorted this way on this table.", p.Field)
	default:
		return fmt.Sprintf("The filter value for %q does not fit the field.", p.Field)
	}
}

func (p *QueryProblem) apiError() error {
	reason := "TABLE_VIEW_FILTER_VALUE_INVALID"
	switch p.Reason {
	case "duplicateSort":
		reason = "TABLE_VIEW_QUERY_INVALID"
	case "notAllowed":
		reason = "TABLE_VIEW_FIELD_NOT_ALLOWED"
	}
	return apierror.New(apierror.Options{Status: apierror.InvalidArgument, Reason: reason, Domain: "tableViews", Message: p.Error(), Metadata: map[string]any{"field": p.Field}})
}

func isDayType(typ string) bool   { return typ == "date" || typ == "datetime" || typ == "datetimeTz" }
func takesNoValue(op string) bool { return op == "empty" || op == "notEmpty" }

// FieldFilterOps returns the declared operators plus the applicable empty and relative date checks.
func FieldFilterOps(field TableSourceField) []string {
	if len(field.Filter) == 0 {
		return nil
	}
	var result []string
	for _, op := range operatorsByType[field.Type] {
		if allowsOperator(field, op) {
			result = append(result, op)
		}
	}
	return result
}

func allowsOperator(field TableSourceField, op string) bool {
	if len(field.Filter) == 0 || !slices.Contains(operatorsByType[field.Type], op) {
		return false
	}
	return takesNoValue(op) || slices.Contains(field.Filter, op) ||
		op == "within" && slices.Contains(field.Filter, "gte") && slices.Contains(field.Filter, "lte")
}

var clockPattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,3})?(Z|[+-](?:(?:0\d|1[0-3]):[0-5]\d|14:00))?$`)

func temporalValue(typ, value string) bool {
	if typ == "date" {
		at, err := time.Parse(time.DateOnly, value)
		return err == nil && at.Year() >= 1000
	}
	match := clockPattern.FindStringSubmatch(value)
	if match == nil || value[:4] < "1000" {
		return false
	}
	if typ == "datetime" {
		_, err := time.Parse("2006-01-02T15:04:05", value)
		return match[1] == "" && err == nil
	}
	at, err := time.Parse(time.RFC3339Nano, value)
	return match[1] != "-00:00" && err == nil && at.UTC().Year() >= 1000 && at.UTC().Year() <= 9999
}

func numericValue(value any) (float64, bool) {
	var number float64
	switch n := value.(type) {
	case float64:
		number = n
	case float32:
		number = float64(n)
	case int:
		number = float64(n)
	case int64:
		number = float64(n)
	case json.Number:
		parsed, err := n.Float64()
		if err != nil {
			return 0, false
		}
		number = parsed
	default:
		return 0, false
	}
	return number, !math.IsNaN(number) && !math.IsInf(number, 0)
}

func checkFilter(source TableSource, filter Filter) *QueryProblem {
	field := source.Fields[filter.Field]
	if !allowsOperator(field, filter.Op) {
		return &QueryProblem{filter.Field, "notAllowed"}
	}
	if takesNoValue(filter.Op) || validFilterValue(field, filter) {
		return nil
	}
	return &QueryProblem{filter.Field, "invalidValue"}
}

func validFilterValue(field TableSourceField, filter Filter) bool {
	text, isText := filter.Value.(string)
	if filter.Op == "within" {
		if isText {
			return text == "today" || text == "thisWeek" || text == "thisMonth"
		}
		n, ok := numericValue(filter.Value)
		return ok && n >= 1 && n <= MaxRelativeDays && math.Trunc(n) == n
	}
	switch field.Type {
	case "number":
		_, ok := numericValue(filter.Value)
		return ok
	case "date", "datetime", "datetimeTz":
		return isText && temporalValue(field.Type, text)
	case "enum":
		return isText && slices.Contains(field.Values, text)
	case "user":
		return isText && text != "" && utf16Length(text) <= 64
	default:
		return isText && text != "" && utf16Length(text) <= 200
	}
}

// CheckViewQuery returns the first field, operator or value outside the table's allow list.
func CheckViewQuery(source TableSource, filters []Filter, sort []Sort) *QueryProblem {
	seen := make(map[string]bool, len(sort))
	for _, item := range sort {
		if !source.Fields[item.ID].Sort {
			return &QueryProblem{item.ID, "notAllowed"}
		}
		if seen[item.ID] {
			return &QueryProblem{item.ID, "duplicateSort"}
		}
		seen[item.ID] = true
	}
	for _, filter := range filters {
		if problem := checkFilter(source, filter); problem != nil {
			return problem
		}
	}
	return nil
}

func invalidQuery(message string) error {
	return viewError(apierror.InvalidArgument, "TABLE_VIEW_QUERY_INVALID", message)
}

// ParseViewQuery reads and validates the list endpoint's filter, orderBy and search parameters.
func ParseViewQuery(source TableSource, values url.Values) (ViewQuery, error) {
	query := ViewQuery{Filters: []Filter{}, Sort: []Sort{}}
	if raw := values.Get("filter"); trimSpace(raw) != "" {
		var input any
		if err := json.Unmarshal([]byte(raw), &input); err != nil {
			return ViewQuery{}, invalidQuery("The filter parameter is not JSON.")
		}
		var err error
		query.Filters, err = parseArray(input, "filters", MaxListFilters, parseFilter)
		if err != nil {
			return ViewQuery{}, invalidQuery("The filter parameter is not a list of filters.")
		}
	}
	if raw := values.Get("orderBy"); trimSpace(raw) != "" {
		parts := strings.Split(raw, ",")
		if len(parts) > MaxViewSorts {
			return ViewQuery{}, invalidQuery("The orderBy parameter is malformed.")
		}
		seen := make(map[string]bool, len(parts))
		for _, part := range parts {
			fields := strings.FieldsFunc(part, isSpace)
			if len(fields) == 0 || len(fields) > 2 || seen[fields[0]] || len(fields) == 2 && fields[1] != "asc" && fields[1] != "desc" {
				return ViewQuery{}, invalidQuery("The orderBy parameter is malformed.")
			}
			seen[fields[0]] = true
			query.Sort = append(query.Sort, Sort{fields[0], len(fields) == 2 && fields[1] == "desc"})
		}
	}
	if problem := CheckViewQuery(source, query.Filters, query.Sort); problem != nil {
		return ViewQuery{}, problem.apiError()
	}
	query.Search = trimSpace(values.Get("search"))
	if utf16Length(query.Search) > MaxSearchLength {
		return ViewQuery{}, invalidQuery("The search parameter is too long.")
	}
	return query, nil
}

// ViewFilter converts a checked query into a repository filter AST. Relative dates use now's time zone.
func ViewFilter(source TableSource, collection string, query ViewQuery, now time.Time) repoinput.Object {
	items := make([]any, 0, len(query.Filters)+1)
	for _, filter := range query.Filters {
		typ := source.Fields[filter.Field].Type
		if filter.Op == "within" && isDayType(typ) {
			start, end := relativeBounds(typ, filter.Value, now)
			if start != "" {
				items = append(items, condition(filter.Field, "$dateNotBefore", start))
			}
			if end != "" {
				items = append(items, condition(filter.Field, "$dateNotAfter", end))
			}
			continue
		}
		if takesNoValue(filter.Op) {
			items = append(items, condition(filter.Field, "$"+filter.Op, nil))
			continue
		}
		if filter.Op == "contains" {
			items = append(items, contains(filter.Field, filter.Value))
			continue
		}
		op := "$" + filter.Op
		if isDayType(typ) {
			op = dateOperators[filter.Op]
		}
		items = append(items, condition(filter.Field, op, filter.Value))
	}
	if query.Search != "" {
		var fields []string
		for name, field := range source.Fields {
			if slices.Contains(field.Filter, "contains") {
				fields = append(fields, name)
			}
		}
		slices.Sort(fields)
		if len(fields) > 0 {
			search := make([]any, 0, len(fields))
			for _, field := range fields {
				search = append(search, contains(field, query.Search))
			}
			items = append(items, repoinput.Object{"kind": "group", "logic": "or", "items": search})
		}
	}
	if len(items) == 0 {
		return nil
	}
	return repoinput.Object{"kind": "filter", "version": 1, "collection": collection, "root": repoinput.Object{"kind": "group", "logic": "and", "items": items}}
}

var dateOperators = map[string]string{"eq": "$dateOn", "ne": "$dateNotOn", "gte": "$dateNotBefore", "lte": "$dateNotAfter"}

func condition(field, operator string, value any) repoinput.Object {
	node := repoinput.Object{"kind": "condition", "path": []string{field}, "operator": operator}
	if value != nil {
		node["value"] = value
	}
	return node
}

func contains(field string, value any) repoinput.Object {
	node := condition(field, "$includes", value)
	node["mode"] = "insensitive"
	return node
}

func relativeDays(value any, now time.Time) (time.Time, time.Time) {
	year, month, day := now.Date()
	calendarDay := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	text, _ := value.(string)
	switch text {
	case "today":
		return calendarDay, calendarDay
	case "thisWeek":
		from := calendarDay.AddDate(0, 0, -(int(calendarDay.Weekday())+6)%7)
		return from, from.AddDate(0, 0, 6)
	case "thisMonth":
		return time.Date(year, month, 1, 0, 0, 0, 0, time.UTC), time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC)
	default:
		days, _ := numericValue(value)
		return calendarDay.AddDate(0, 0, 1-int(days)), calendarDay
	}
}

func localDayStart(day time.Time, zone *time.Location) time.Time {
	// Use both adjacent offsets so a repeated midnight selects its first occurrence.
	_, before := day.Add(-26 * time.Hour).In(zone).Zone()
	_, after := day.Add(26 * time.Hour).In(zone).Zone()
	earlierOffset := day.Add(-time.Duration(before) * time.Second)
	laterOffset := day.Add(-time.Duration(after) * time.Second)
	_, actualBefore := earlierOffset.In(zone).Zone()
	_, actualAfter := laterOffset.In(zone).Zone()
	if actualBefore == before && (actualAfter != after || !earlierOffset.After(laterOffset)) {
		return earlierOffset
	}
	if actualAfter == after {
		return laterOffset
	}
	// When midnight falls in a gap, move forward by the offset change.
	return earlierOffset
}

func dayBound(typ string, day time.Time, end bool, zone *time.Location) string {
	if day.Year() < 1000 || day.Year() > 9999 {
		return ""
	}
	date := day.Format(time.DateOnly)
	switch typ {
	case "date":
		return date
	case "datetime":
		if end {
			return date + "T23:59:59.999"
		}
		return date + "T00:00:00.000"
	default:
		at := localDayStart(day, zone)
		if end {
			at = localDayStart(day.AddDate(0, 0, 1), zone).Add(-time.Millisecond)
		}
		if year := at.UTC().Year(); year >= 1000 && year <= 9999 {
			return at.UTC().Format(instantLayout)
		}
		return ""
	}
}

func relativeBounds(typ string, value any, now time.Time) (string, string) {
	from, to := relativeDays(value, now)
	return dayBound(typ, from, false, now.Location()), dayBound(typ, to, true, now.Location())
}

// ResolveViewFilters expands relative dates in now's zone and resolves the current user marker.
func ResolveViewFilters(source TableSource, filters []Filter, now time.Time, userID string) []Filter {
	result := make([]Filter, 0, len(filters))
	for _, filter := range filters {
		typ := source.Fields[filter.Field].Type
		if filter.Op == "within" && isDayType(typ) {
			start, end := relativeBounds(typ, filter.Value, now)
			if start != "" {
				result = append(result, Filter{filter.Field, "gte", start})
			}
			if end != "" {
				result = append(result, Filter{filter.Field, "lte", end})
			}
			continue
		}
		if value, ok := filter.Value.(string); typ == "user" && userID != "" && ok && value == CurrentUser {
			filter.Value = userID
		}
		result = append(result, filter)
	}
	return result
}

// ViewSort returns a stable Repository sort. Empty tiebreak uses id.
func ViewSort(collection string, sort, fallback []Sort, tiebreak string) repoinput.Object {
	if tiebreak == "" {
		tiebreak = "id"
	}
	if len(sort) == 0 {
		sort = fallback
	}
	items := make([]any, 0, len(sort)+1)
	hasTiebreak := false
	for _, item := range sort {
		direction := "asc"
		if item.Desc {
			direction = "desc"
		}
		items = append(items, sortItem(item.ID, direction))
		hasTiebreak = hasTiebreak || item.ID == tiebreak
	}
	if !hasTiebreak {
		items = append(items, sortItem(tiebreak, "asc"))
	}
	return repoinput.Object{"kind": "sort", "version": 1, "collection": collection, "items": items}
}

func sortItem(id, direction string) repoinput.Object {
	return repoinput.Object{"kind": "field", "path": []string{id}, "direction": direction}
}
