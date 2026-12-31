package tableviews

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"nocobase.local/server/internal/apierror"
)

const (
	MinColumnWidth      = 48
	MaxColumnWidth      = 1200
	MaxFrozenColumns    = 5
	MaxViewConfigLength = 16 * 1024
)

type Column struct {
	ID      string `json:"id"`
	Visible bool   `json:"visible"`
	Label   string `json:"label,omitempty"`
	Width   *int   `json:"width,omitempty"`
}

type TableViewConfig struct {
	Version     int      `json:"version"`
	Columns     []Column `json:"columns"`
	FreezeFirst bool     `json:"freezeFirst"`
	FreezeCount *int     `json:"freezeCount,omitempty"`
	Sort        []Sort   `json:"sort"`
	Filters     []Filter `json:"filters"`
	Density     string   `json:"density"`
	PageSize    int      `json:"pageSize"`
}

func (c TableViewConfig) FrozenCount() int {
	if c.FreezeCount != nil {
		return max(0, min(MaxFrozenColumns, *c.FreezeCount))
	}
	if c.FreezeFirst {
		return 1
	}
	return 0
}

// AllowedViewConfig drops sort and filters that a table no longer supports.
func AllowedViewConfig(source TableSource, config TableViewConfig) TableViewConfig {
	sort := make([]Sort, 0, len(config.Sort))
	for _, item := range config.Sort {
		if source.Fields[item.ID].Sort && !slices.ContainsFunc(sort, func(other Sort) bool { return item.ID == other.ID }) {
			sort = append(sort, item)
		}
	}
	config.Sort = sort
	filters := make([]Filter, 0, len(config.Filters))
	for _, item := range config.Filters {
		if checkFilter(source, item) == nil {
			filters = append(filters, item)
		}
	}
	config.Filters = filters
	if config.Columns == nil {
		config.Columns = []Column{}
	}
	return config
}

func utf16Length(s string) int {
	n := 0
	for _, ch := range s {
		n++
		if ch > '\uffff' {
			n++
		}
	}
	return n
}

// ECMAScript whitespace is used for compatibility with String.trim and orderBy.
func isSpace(c rune) bool {
	return c >= '\t' && c <= '\r' || c >= '\u2000' && c <= '\u200a' || strings.ContainsRune(" \u00a0\u1680\u2028\u2029\u202f\u205f\u3000\ufeff", c)
}

func trimSpace(s string) string { return strings.TrimFunc(s, isSpace) }

func invalidInput(path, reason, detail string) error {
	return apierror.New(apierror.Options{
		Status: apierror.InvalidArgument, Domain: apierror.AppDomain, Reason: "INVALID_INPUT",
		Message:         "The request contains invalid fields.",
		FieldViolations: []apierror.FieldViolation{{Field: path, Reason: reason, Description: detail}},
	})
}

func object(input any, path string, keys ...string) (map[string]any, error) {
	value, ok := input.(map[string]any)
	if !ok {
		return nil, invalidInput(path, "invalid_type", "Expected an object.")
	}
	for key := range value {
		if !slices.Contains(keys, key) {
			return nil, invalidInput(path, "unrecognized_keys", "Unexpected key: "+strconv.Quote(key)+".")
		}
	}
	return value, nil
}

func parseString(value any, path string, minLen, maxLen int) (string, error) {
	text, ok := value.(string)
	if !ok {
		return "", invalidInput(path, "invalid_type", "Expected a string.")
	}
	length := utf16Length(text)
	if length < minLen {
		return "", invalidInput(path, "too_small", fmt.Sprintf("Expected at least %d characters.", minLen))
	}
	if length > maxLen {
		return "", invalidInput(path, "too_big", fmt.Sprintf("Expected at most %d characters.", maxLen))
	}
	return text, nil
}

func parseInt(value any, path string, minValue, maxValue int) (int, error) {
	number, ok := numericValue(value)
	if !ok || math.Trunc(number) != number {
		return 0, invalidInput(path, "invalid_type", "Expected an integer.")
	}
	if number < float64(minValue) {
		return 0, invalidInput(path, "too_small", fmt.Sprintf("Expected a value of at least %d.", minValue))
	}
	if number > float64(maxValue) {
		return 0, invalidInput(path, "too_big", fmt.Sprintf("Expected a value of at most %d.", maxValue))
	}
	return int(number), nil
}

func parseArray[T any](value any, path string, limit int, parse func(any, string) (T, error)) ([]T, error) {
	items, ok := value.([]any)
	if !ok {
		return nil, invalidInput(path, "invalid_type", "Expected an array.")
	}
	if len(items) > limit {
		return nil, invalidInput(path, "too_big", fmt.Sprintf("Expected at most %d items.", limit))
	}
	result := make([]T, 0, len(items))
	for index, item := range items {
		entry, err := parse(item, path+"."+strconv.Itoa(index))
		if err != nil {
			return nil, err
		}
		result = append(result, entry)
	}
	return result, nil
}

func parseColumn(input any, path string) (Column, error) {
	obj, err := object(input, path, "id", "visible", "label", "width")
	if err != nil {
		return Column{}, err
	}
	id, err := parseString(obj["id"], path+".id", 1, 100)
	if err != nil {
		return Column{}, err
	}
	visible, ok := obj["visible"].(bool)
	if !ok {
		return Column{}, invalidInput(path+".visible", "invalid_type", "Expected a boolean.")
	}
	column := Column{ID: id, Visible: visible}
	if label, exists := obj["label"]; exists {
		if text, ok := label.(string); ok {
			label = trimSpace(text)
		}
		column.Label, err = parseString(label, path+".label", 1, 100)
		if err != nil {
			return Column{}, err
		}
	}
	if width, exists := obj["width"]; exists {
		parsed, err := parseInt(width, path+".width", MinColumnWidth, MaxColumnWidth)
		if err != nil {
			return Column{}, err
		}
		column.Width = &parsed
	}
	return column, nil
}

func parseSort(input any, path string) (Sort, error) {
	obj, err := object(input, path, "id", "desc")
	if err != nil {
		return Sort{}, err
	}
	id, err := parseString(obj["id"], path+".id", 1, 100)
	if err != nil {
		return Sort{}, err
	}
	desc, ok := obj["desc"].(bool)
	if !ok {
		return Sort{}, invalidInput(path+".desc", "invalid_type", "Expected a boolean.")
	}
	return Sort{id, desc}, nil
}

func parseFilter(input any, path string) (Filter, error) {
	obj, err := object(input, path, "field", "op", "value")
	if err != nil {
		return Filter{}, err
	}
	field, err := parseString(obj["field"], path+".field", 1, 100)
	if err != nil {
		return Filter{}, err
	}
	op, ok := obj["op"].(string)
	if !ok || !slices.Contains(allOperators, op) {
		return Filter{}, invalidInput(path+".op", "invalid_value", "Expected a table view filter operator.")
	}
	value := obj["value"]
	if text, ok := value.(string); ok {
		if utf16Length(text) > 200 {
			return Filter{}, invalidInput(path+".value", "too_big", "Expected at most 200 characters.")
		}
	} else {
		number, ok := numericValue(value)
		if !ok {
			return Filter{}, invalidInput(path+".value", "invalid_union", "Expected a string or a finite number.")
		}
		if number == 0 {
			number = 0 // Match JSON.stringify's representation of negative zero, including in receipt digests.
		}
		value = number
	}
	return Filter{field, op, value}, nil
}

func parseConfig(input any) (TableViewConfig, error) {
	var config TableViewConfig
	obj, err := object(input, "config", "version", "columns", "freezeFirst", "freezeCount", "sort", "filters", "density", "pageSize")
	if err != nil {
		return config, err
	}
	if obj["version"] != float64(1) {
		return config, invalidInput("config.version", "invalid_value", "Expected version 1.")
	}
	config.Version = 1
	config.Columns, err = parseArray(obj["columns"], "config.columns", 100, parseColumn)
	if err != nil {
		return config, err
	}
	var ok bool
	config.FreezeFirst, ok = obj["freezeFirst"].(bool)
	if !ok {
		return config, invalidInput("config.freezeFirst", "invalid_type", "Expected a boolean.")
	}
	if value, exists := obj["freezeCount"]; exists {
		count, err := parseInt(value, "config.freezeCount", 0, MaxFrozenColumns)
		if err != nil {
			return config, err
		}
		config.FreezeCount = &count
	}
	config.Sort, err = parseArray(obj["sort"], "config.sort", MaxViewSorts, parseSort)
	if err != nil {
		return config, err
	}
	config.Filters, err = parseArray(obj["filters"], "config.filters", MaxViewFilters, parseFilter)
	if err != nil {
		return config, err
	}
	config.Density, _ = obj["density"].(string)
	if !slices.Contains([]string{"compact", "standard", "comfortable"}, config.Density) {
		return config, invalidInput("config.density", "invalid_value", "Expected a table view density.")
	}
	config.PageSize, err = parseInt(obj["pageSize"], "config.pageSize", 10, 100)
	if err != nil {
		return config, err
	}
	if !slices.Contains([]int{10, 20, 50, 100}, config.PageSize) {
		return config, invalidInput("config.pageSize", "custom", "Expected a page size of 10, 20, 50 or 100.")
	}
	var wire bytes.Buffer
	encoder := json.NewEncoder(&wire)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(config); err != nil {
		return config, err
	}
	if configJSONLength(wire.String())-1 > MaxViewConfigLength {
		return config, invalidInput("config", "custom", "The view configuration is too large.")
	}
	return config, nil
}

// encoding/json still escapes line and paragraph separators with HTML escaping disabled.
func configJSONLength(wire string) int {
	length := utf16Length(wire)
	for i := 0; i < len(wire); i++ {
		if wire[i] == '\\' {
			if strings.HasPrefix(wire[i:], `\u2028`) || strings.HasPrefix(wire[i:], `\u2029`) {
				length -= 5
			}
			i++
		}
	}
	return length
}
