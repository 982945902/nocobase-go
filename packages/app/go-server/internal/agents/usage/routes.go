// Package usage serves the Agents run and model usage reports.
package usage

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
)

const dayLayout = "2006-01-02"

var dimensions = []string{"agent", "person", "group", "subject", "day", "model", "tool", "type"}

type service struct {
	db       *sql.DB
	postgres bool
	subjects map[string]SubjectReporter
}

// Register installs the personal and settings usage routes for the Default template.
func Register(mux *http.ServeMux, h *host.Host) error {
	return RegisterWithSubjects(mux, h, nil)
}

// RegisterWithSubjects also resolves reporting facts for application subject kinds.
func RegisterWithSubjects(mux *http.ServeMux, h *host.Host, subjects map[string]SubjectReporter) error {
	s := service{db: h.DB, postgres: database.IsPostgres(h.DB), subjects: subjects}
	for _, admin := range []bool{false, true} {
		base := "/api/me/agents/usage"
		if admin {
			base = "/api/settings/agents/usage"
		}
		for _, suffix := range []string{"", "/groups", "/models"} {
			mux.HandleFunc("GET "+base+suffix, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
				ctx := r.Context()
				var permissions *authorization.Permissions
				var err error
				if admin {
					permissions, err = h.Permissions(r)
				} else {
					permissions, err = h.Person(r)
				}
				if err != nil {
					return err
				}
				if admin && !permissions.Can(ctx, authorization.ActionAccess("agents.prices", "read")) {
					return apierror.New(apierror.Options{Status: apierror.PermissionDenied, Reason: "FORBIDDEN", Domain: "agents", Message: "This needs agents.prices read permission."})
				}
				q, err := parseQuery(r.URL.Query(), suffix == "", time.Now())
				if err != nil {
					return err
				}
				who := caller{user: permissions.Principal().ID, allRuns: admin}
				var data any
				switch suffix {
				case "/groups":
					data, err = s.usageGroups(ctx, who, q)
				case "/models":
					data, err = s.modelUsage(ctx, who, q)
				default:
					data, err = s.runUsage(ctx, who, q)
				}
				if err != nil {
					return err
				}
				w.Header().Set("Content-Type", "application/json")
				return json.NewEncoder(w).Encode(struct {
					Data any `json:"data"`
				}{Data: data})
			}))
		}
	}
	return nil
}

type caller struct {
	user    string
	allRuns bool
}

type query struct {
	start, end                       time.Time
	unbounded, series                bool
	groupBy, groupID, agentID        string
	agentType, userID, kind, subject string
}

func parseQuery(values url.Values, run bool, now time.Time) (query, error) {
	var q query
	type limitedField struct {
		name string
		max  int
	}
	fields := []limitedField{{"from", 40}, {"to", 40}}
	if run {
		fields = append(fields, limitedField{"groupId", 200}, limitedField{"agentId", 200},
			limitedField{"userId", 200}, limitedField{"subjectKind", 64}, limitedField{"subjectId", 200})
	}
	var issues []apierror.InputIssue
	issue := func(field, code, message string) {
		issues = append(issues, apierror.InputIssue{Path: []any{field}, Code: code, Message: message})
	}
	for _, field := range fields {
		if !values.Has(field.name) {
			continue
		}
		value := values.Get(field.name)
		if value == "" {
			issue(field.name, "too_small", "The value cannot be empty.")
		} else if utf16Length(value) > field.max {
			issue(field.name, "too_big", "The value is too long.")
		}
	}
	if run {
		q.groupBy = "agent"
		if values.Has("groupBy") {
			q.groupBy = values.Get("groupBy")
			if !slices.Contains(dimensions, q.groupBy) {
				issue("groupBy", "invalid_value", "The grouping is invalid.")
			}
		}
		q.groupID, q.agentID, q.userID = values.Get("groupId"), values.Get("agentId"), values.Get("userId")
		q.agentType = values.Get("agentType")
		if values.Has("agentType") && q.agentType != "online" && q.agentType != "runner" {
			issue("agentType", "invalid_value", "The agent type is invalid.")
		}
		q.kind, q.subject = values.Get("subjectKind"), values.Get("subjectId")
		if (q.kind == "") != (q.subject == "") {
			issue("subjectId", "custom", "`subjectKind` and `subjectId` are given together.")
		}
		if values.Has("series") {
			switch values.Get("series") {
			case "true":
				q.series = true
			case "false":
			default:
				issue("series", "invalid_value", "The series flag must be true or false.")
			}
		}
	}
	if len(issues) > 0 {
		return q, apierror.InvalidInput(issues)
	}
	to := now.UTC().Truncate(24 * time.Hour)
	if values.Has("to") {
		var err error
		to, err = parseDay(values.Get("to"), "to")
		if err != nil {
			return q, err
		}
	}
	q.end = to.AddDate(0, 0, 1)
	q.start = q.end.AddDate(0, 0, -30)
	if values.Has("from") {
		var err error
		q.start, err = parseDay(values.Get("from"), "from")
		if err != nil {
			return q, err
		}
	} else if q.subject != "" {
		q.start = time.Unix(0, 0).UTC()
		q.unbounded = true
		return q, nil
	}
	if !q.start.Before(q.end) || q.start.Before(q.end.AddDate(0, 0, -366)) {
		return q, invalid("from must not be after to, and a report covers at most 366 days.")
	}
	return q, nil
}

func parseDay(value, field string) (time.Time, error) {
	day, err := time.Parse(dayLayout, value)
	if err != nil || day.Format(dayLayout) != value {
		return time.Time{}, invalid(field + " must be a date (YYYY-MM-DD).")
	}
	return day, nil
}

// Query schemas and model patterns measure strings in UTF-16 code units.
func utf16Length(value string) int {
	length := 0
	for _, character := range value {
		length++
		if character > 0xffff {
			length++
		}
	}
	return length
}

func invalid(message string) error {
	return apierror.New(apierror.Options{Status: apierror.InvalidArgument, Reason: "INVALID_REQUEST", Domain: "agents", Message: message})
}

func (s service) dateBounds(q query) []any {
	if s.postgres || database.IsMySQL(s.db) || database.IsOracle(s.db) {
		return []any{q.start, q.end}
	}
	// SQLite stores UTC ISO text. A midnight prefix bounds every precision of fractional second.
	const midnight = "2006-01-02T00:00:00"
	return []any{q.start.Format(midnight), q.end.Format(midnight)}
}
