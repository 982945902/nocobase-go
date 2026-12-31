package department

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

func textLength(s string) int {
	n := 0
	for _, r := range s {
		n++
		if r > 0xffff {
			n++
		}
	}
	return n
}

func validID(id string) bool { return id != "" && textLength(id) <= 64 }

func validName(field string, name *string, limit int) error {
	*name = strings.TrimSpace(*name)
	if *name == "" || textLength(*name) > limit {
		return invalidField(field, fmt.Sprintf("Expected a name of 1 to %d characters.", limit))
	}
	return nil
}

type queryValues struct {
	values url.Values
	err    error
}

func (q *queryValues) reject(field, message string) {
	if q.err == nil {
		q.err = invalidField(field, message)
	}
}

func (q *queryValues) strict(keys ...string) {
	for key := range q.values {
		if !slices.Contains(keys, key) {
			q.reject(key, "Unknown query parameter.")
		}
	}
}

func (q *queryValues) single(key string) string {
	if len(q.values[key]) > 1 {
		q.reject(key, "Expected a single value.")
	}
	return q.values.Get(key)
}

func (q *queryValues) text(key string, max int) string {
	v := q.single(key)
	if textLength(v) > max {
		q.reject(key, fmt.Sprintf("Expected up to %d characters.", max))
	}
	return v
}

func (q *queryValues) id(key string) string {
	v := q.text(key, 64)
	if q.values.Has(key) && !validID(v) {
		q.reject(key, "Expected an identifier of 1 to 64 characters.")
	}
	return v
}

func (q *queryValues) enum(key string, options ...string) string {
	if !q.values.Has(key) {
		return ""
	}
	v := q.text(key, 64)
	if !slices.Contains(options, v) {
		q.reject(key, "Expected one of: "+strings.Join(options, ", ")+".")
	}
	return v
}

func (q *queryValues) number(key string, fallback, max int) int {
	if !q.values.Has(key) {
		return fallback
	}
	v := strings.TrimSpace(q.text(key, 128))
	n, err := strconv.ParseFloat(v, 64)
	if strings.HasPrefix(v, "0x") || strings.HasPrefix(v, "0X") || strings.HasPrefix(v, "0b") || strings.HasPrefix(v, "0B") || strings.HasPrefix(v, "0o") || strings.HasPrefix(v, "0O") {
		i, parseErr := strconv.ParseUint(v, 0, 64)
		n, err = float64(i), parseErr
	}
	if err != nil || strings.Contains(v, "_") || n < 1 || n > float64(max) || math.Trunc(n) != n {
		q.reject(key, fmt.Sprintf("Expected an integer from 1 to %d.", max))
		return fallback
	}
	return int(n)
}

func (q *queryValues) ids(key string, max int, required bool) []string {
	if !q.values.Has(key) && !required {
		return nil
	}
	v := q.text(key, 65*max)
	ids := strings.Split(v, ",")
	if len(ids) > max {
		q.reject(key, fmt.Sprintf("Expected up to %d identifiers.", max))
	}
	for _, id := range ids {
		if !validID(id) || strings.IndexFunc(id, unicode.IsSpace) >= 0 {
			q.reject(key, "Expected comma-separated identifiers without whitespace.")
			break
		}
	}
	return ids
}

type paging struct{ page, size int }

func (q *queryValues) paging(fixed bool) paging {
	page := q.number("page", 1, 1<<53-1)
	size := q.number("pageSize", 20, 50)
	if fixed && size != 10 && size != 20 && size != 50 {
		q.reject("pageSize", "Expected one of: 10, 20, 50.")
	}
	return paging{page, size}
}

func (p paging) meta(total int) object {
	return object{"total": total, "page": p.page, "pageSize": p.size}
}

func (p paging) bounds(total int) (int, int) {
	if p.page-1 > total/p.size {
		return total, total
	}
	start := (p.page - 1) * p.size
	return start, start + min(p.size, total-start)
}

type field[T any] struct {
	present bool
	value   T
}

func (f *field[T]) UnmarshalJSON(raw []byte) error {
	f.present = true
	if bytes.Equal(raw, []byte("null")) {
		return errors.New("expected a non-null value")
	}
	return decodeStrict(bytes.NewReader(raw), &f.value)
}

type nullableID struct {
	present bool
	value   *string
}

func (f *nullableID) UnmarshalJSON(raw []byte) error {
	f.present = true
	if err := json.Unmarshal(raw, &f.value); err != nil {
		return err
	}
	if f.value != nil && !validID(*f.value) {
		return errors.New("invalid identifier")
	}
	return nil
}

func decodeStrict(reader io.Reader, target any) error {
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		if err != nil {
			return err
		}
		return errors.New("expected a single JSON value")
	}
	return nil
}

func readBody[T any](r request, allowMissing bool) (T, error) {
	var zero T
	var result *T
	err := decodeStrict(r.Body, &result)
	if err == nil {
		if result == nil {
			return zero, invalidField("", "Expected a JSON object.")
		}
		return *result, nil
	}
	if errors.Is(err, io.EOF) {
		if allowMissing {
			return zero, nil
		}
		return zero, invalidField("", "Expected a JSON object.")
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return zero, failure("BODY_TOO_LARGE", nil)
	}
	var fieldError *json.UnmarshalTypeError
	if errors.As(err, &fieldError) {
		return zero, invalidField(fieldError.Field, fmt.Sprintf("Expected %s.", fieldError.Type))
	}
	if strings.HasPrefix(err.Error(), "json: unknown field ") {
		key := strings.TrimPrefix(err.Error(), "json: unknown field ")
		return zero, invalidField(strings.Trim(key, `"`), "Unknown field.")
	}
	return zero, invalidField("", "Expected a valid JSON object.")
}

type createDepartmentInput struct {
	Name   string     `json:"name"`
	Parent nullableID `json:"parentId"`
}

type updateDepartmentInput struct {
	Name    field[string]   `json:"name"`
	Parent  nullableID      `json:"parentId"`
	Leaders field[[]string] `json:"leaderIds"`
}

type assignmentInput struct {
	DepartmentID string      `json:"departmentId"`
	JobTitle     nullableID  `json:"jobTitleId"`
	Primary      field[bool] `json:"isPrimary"`
	Leader       field[bool] `json:"isLeader"`
}

type memberInput struct {
	UserID   string      `json:"userId"`
	JobTitle nullableID  `json:"jobTitleId"`
	Leader   field[bool] `json:"isLeader"`
}

type replaceInput struct {
	Assignments field[[]assignmentInput]          `json:"assignments"`
	Extensions  field[map[string]json.RawMessage] `json:"extensions"`
}

type addInput struct {
	Members []memberInput `json:"members"`
}

type createTitleInput struct {
	Name string `json:"name"`
}

type updateTitleInput struct {
	Name    field[string] `json:"name"`
	Enabled field[bool]   `json:"enabled"`
}

type syncInput struct {
	DryRun field[bool] `json:"dryRun"`
}

type disposition struct {
	present    bool
	department string
}

func (d *disposition) UnmarshalJSON(raw []byte) error {
	d.present = true
	if bytes.Equal(raw, []byte(`"leave"`)) {
		return nil
	}
	var target struct {
		ID string `json:"departmentId"`
	}
	if err := decodeStrict(bytes.NewReader(raw), &target); err != nil {
		return err
	}
	if !validID(target.ID) {
		return errors.New("invalid disposition department")
	}
	d.department = target.ID
	return nil
}

type removeInput struct {
	Members struct {
		Default disposition `json:"default"`
		Groups  []struct {
			To          disposition `json:"to"`
			Assignments []string    `json:"assignmentIds"`
		} `json:"groups"`
		Expected struct {
			Count   *int    `json:"count"`
			Version *string `json:"version"`
		} `json:"expected"`
	} `json:"members"`
	Records struct {
		Mode       string        `json:"mode"`
		Department field[string] `json:"departmentId"`
	} `json:"records"`
}

func (in removeInput) validate() error {
	if in.Members.Groups == nil || len(in.Members.Groups) > 5000 {
		return invalidField("members.groups", "Expected at most 5,000 groups.")
	}
	if in.Members.Expected.Count == nil || *in.Members.Expected.Count < 0 {
		return invalidField("members.expected.count", "Expected a non-negative integer.")
	}
	if in.Members.Expected.Version == nil {
		return invalidField("members.expected.version", "Expected a version string.")
	}
	total := 0
	for i, g := range in.Members.Groups {
		if !g.To.present {
			return invalidField(fmt.Sprintf("members.groups.%d.to", i), "Expected a destination.")
		}
		total += len(g.Assignments)
		if len(g.Assignments) == 0 || slices.ContainsFunc(g.Assignments, func(id string) bool { return !validID(id) }) {
			return invalidField(fmt.Sprintf("members.groups.%d.assignmentIds", i), "Expected one or more assignment identifiers.")
		}
	}
	if total > 50000 {
		return invalidField("members.groups", "Expected at most 50,000 assignment identifiers.")
	}
	switch in.Records.Mode {
	case "archive":
		if in.Records.Department.present {
			return invalidField("records.departmentId", "Unknown field.")
		}
	case "transfer":
		if !validID(in.Records.Department.value) {
			return invalidField("records.departmentId", "Expected a department identifier.")
		}
	default:
		return invalidField("records.mode", "Expected archive or transfer.")
	}
	return nil
}
