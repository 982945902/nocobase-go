package approvals

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/migration"
)

type peopleQuery struct {
	key, search string
	pageSize    int
	disabled    bool
}

func readPeopleQuery(query url.Values) (peopleQuery, error) {
	out := peopleQuery{key: query.Get("approvalKey"), search: strings.TrimSpace(query.Get("q")), pageSize: 20, disabled: query.Get("disabled") == "true"}
	var issues []apierror.InputIssue
	issue := func(field, code, message string) {
		issues = append(issues, apierror.InputIssue{Path: []any{field}, Code: code, Message: message})
	}
	if query.Has("approvalKey") && !keyPattern.MatchString(out.key) {
		issue("approvalKey", "invalid_format", "Invalid string: must match pattern /"+keyPattern.String()+"/")
	}
	if query.Has("pageSize") {
		raw := strings.TrimSpace(query.Get("pageSize"))
		size, err := strconv.ParseFloat(raw, 64)
		if raw == "" {
			size, err = 0, nil
		}
		switch {
		case err != nil || math.IsNaN(size):
			issue("pageSize", "invalid_type", "Invalid input: expected number, received NaN")
		case math.IsInf(size, 0) || math.Trunc(size) != size:
			issue("pageSize", "invalid_type", "Invalid input: expected int, received number")
		case size < 1:
			issue("pageSize", "too_small", "Too small: expected number to be >=1")
		case size > 100:
			issue("pageSize", "too_big", "Too big: expected number to be <=100")
		default:
			out.pageSize = int(size)
		}
	}
	if query.Has("q") {
		length := 0
		for _, runeValue := range out.search {
			length += utf16.RuneLen(runeValue)
		}
		switch {
		case length == 0:
			issue("q", "too_small", "Too small: expected string to have >=1 characters")
		case length > 100:
			issue("q", "too_big", "Too big: expected string to have <=100 characters")
		}
	}
	if raw := query.Get("disabled"); query.Has("disabled") && raw != "true" && raw != "false" {
		issue("disabled", "invalid_value", `Invalid option: expected one of "true"|"false"`)
	}
	if len(issues) > 0 {
		return out, apierror.InvalidInput(issues)
	}
	return out, nil
}

func (s *service) peopleSnapshot(ctx context.Context, v viewer, values url.Values) (object, error) {
	query, err := readPeopleQuery(values)
	if err != nil {
		return nil, err
	}
	db := s.db()
	detailed := v.can(ctx, documentsResource, "view") && v.can(ctx, documentsResource, "manage") || v.can(ctx, flowsResource, "view") && v.can(ctx, flowsResource, "configure")
	result := object{"detailed": detailed}
	if !detailed {
		if !v.personal {
			return result, nil
		}
		open, err := hasOpenTask(ctx, db, v.id)
		if err != nil {
			return nil, err
		}
		result["open"] = open
		if !open {
			if query.key == "" {
				return result, nil
			}
			startable, err := s.hasStartablePeopleField(ctx, db, v, query.key)
			if err != nil {
				return nil, err
			}
			if !startable {
				return result, nil
			}
			result["startable"] = query.key
		}
	}
	if !query.disabled {
		people, err := directoryPeople(ctx, db, query, detailed)
		if err != nil {
			return nil, err
		}
		result["rows"] = people
	}
	return result, nil
}

func (s *service) lookupPeople(w http.ResponseWriter, r *http.Request, v viewer) error {
	snapshot, err := s.peopleSnapshot(r.Context(), v, r.URL.Query())
	if err != nil {
		return err
	}
	if snapshot["detailed"] != true && snapshot["open"] != true && snapshot["startable"] == nil {
		return approvalError(apierror.PermissionDenied, "PERMISSION_DENIED", "People lookup is unavailable here.")
	}
	data, ok := snapshot["rows"].([]object)
	if !ok {
		return approvalError(apierror.PermissionDenied, "FEATURE_UNAVAILABLE", "Listing disabled people needs an extension that uses them.")
	}
	for _, row := range data {
		name, username := asString(row["name"]), asString(row["username"])
		if name == "" {
			name = username
		}
		if name == "" {
			name = asString(row["id"])
		}
		row["nickname"] = name
		delete(row, "name")
		if snapshot["detailed"] != true && name == username {
			delete(row, "username")
		}
	}
	return respondList(w, data, object{})
}

func hasOpenTask(ctx context.Context, db migration.Conn, id string) (bool, error) {
	var open bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM approval_flow_tasks WHERE assignee_id=? AND status IN ('pending','waiting'))`, id).Scan(&open)
	return open, err
}

func (s *service) hasStartablePeopleField(ctx context.Context, db migration.Conn, v viewer, key string) (bool, error) {
	_, model, err := s.live(ctx, db, key, v)
	if err != nil {
		var e *apierror.Error
		if errors.As(err, &e) {
			switch e.Payload("").Reason {
			case "APPROVAL_DISABLED", "APPROVAL_FLOW_NOT_FOUND", "VERSION_NOT_FOUND", "NOT_INITIATOR":
				return false, nil
			}
		}
		return false, err
	}
	access := model.access(nil, "start")
	for _, field := range model.Fields {
		level := access[asString(field["name"])]
		if (level == "edit" || level == "req") && field["readOnly"] != true && hasPeopleField(field) {
			return true, nil
		}
	}
	return false, nil
}

func hasPeopleField(field object) bool {
	source := relationSource(field)
	if source["target"] == "users" {
		return true
	}
	for _, child := range asList(source["fields"]) {
		if hasPeopleField(asObject(child)) {
			return true
		}
	}
	return false
}

var peopleLikeEscape = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

func directoryPeople(ctx context.Context, db migration.Conn, query peopleQuery, detailed bool) ([]object, error) {
	const active = `kind='person' AND disabled_at IS NULL AND deleted_at IS NULL`
	sameName := `n.name=u.name`
	if approvalMySQL(db) {
		// MySQL's default collation can group differently spelled display names.
		sameName += ` AND CAST(n.name AS BINARY)=CAST(u.name AS BINARY)`
	}
	statement := `SELECT u.id,u.name,COALESCE(u.username,''),COALESCE(u.email,''),
		CASE WHEN EXISTS (SELECT 1 FROM "user" n WHERE ` + active + ` AND ` + sameName + ` AND n.id<>u.id) THEN 1 ELSE 0 END
		FROM "user" u WHERE ` + active
	var args []any
	if query.search != "" {
		pattern := "%" + peopleLikeEscape.Replace(query.search) + "%"
		statement += ` AND (lower(u.name) LIKE lower(?) ESCAPE '!' OR lower(u.username) LIKE lower(?) ESCAPE '!' OR lower(u.email) LIKE lower(?) ESCAPE '!')`
		args = append(args, pattern, pattern, pattern)
	}
	rows, err := db.QueryContext(ctx, statement+` ORDER BY u.id LIMIT ?`, append(args, query.pageSize)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	data := []object{}
	for rows.Next() {
		var id, name string
		var nullableUsername, nullableEmail sql.NullString
		var ambiguous bool
		if err := rows.Scan(&id, &name, &nullableUsername, &nullableEmail, &ambiguous); err != nil {
			return nil, err
		}
		username, email := nullableUsername.String, nullableEmail.String
		person := object{"id": id, "name": name}
		if username != "" {
			person["username"] = username
		}
		if detailed && email != "" {
			masked := "***"
			if at := strings.LastIndexByte(email, '@'); at > 0 {
				_, width := utf8.DecodeRuneInString(email)
				masked = email[:width] + masked + email[at:]
			}
			person["email"] = masked
		}
		if name != "" && ambiguous {
			person["ambiguous"] = true
		}
		data = append(data, person)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if detailed && len(data) > 0 {
		if err := directoryRoles(ctx, db, data); err != nil {
			return nil, err
		}
	}
	return data, nil
}

func directoryRoles(ctx context.Context, db migration.Conn, people []object) error {
	args := make([]any, 0, len(people))
	roles := make(map[string][]string, len(people))
	for _, person := range people {
		args = append(args, person["id"])
		roles[asString(person["id"])] = []string{}
	}
	params := strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")
	rows, err := db.QueryContext(ctx, `SELECT subject_id,permission_set_key
		FROM authorization_permission_set_assignments
		WHERE subject_type='user' AND permission_set_key<>'member' AND subject_id IN (`+params+`) ORDER BY id`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var person, role string
		if err := rows.Scan(&person, &role); err != nil {
			return err
		}
		roles[person] = append(roles[person], role)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, person := range people {
		person["roles"] = roles[asString(person["id"])]
	}
	return nil
}
