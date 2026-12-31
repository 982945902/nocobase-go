package organization

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
)

const prefix = "/api/organization"
const DepartmentSubject = "organization.department"

// Service exposes the live directory and application-defined department sources.
type Service struct {
	db      *sql.DB
	authz   *authorization.Service
	sources map[string]DepartmentSource
}

// Register installs the live routes, settings, subject source and record selectors.
func Register(mux *http.ServeMux, h *host.Host) error { return RegisterWithSources(mux, h, nil) }

// RegisterWithSources also installs the department choice definitions supplied by the application.
func RegisterWithSources(mux *http.ServeMux, h *host.Host, sources map[string]DepartmentSource) error {
	if mux == nil || h == nil || h.DB == nil || h.Authz == nil || h.Principal == nil {
		return fmt.Errorf("organization requires a router, database, authentication and authorization")
	}
	s := &Service{db: h.DB, authz: h.Authz, sources: make(map[string]DepartmentSource, len(sources))}
	for name, source := range sources {
		if err := s.RegisterSource(name, source); err != nil {
			return err
		}
	}
	if err := s.registerPermissions(); err != nil {
		return err
	}
	dialect := databaseDialect(h.DB)
	read := func(path string, run func(*http.Request, *sql.Tx, *directory) (envelope, error)) {
		s.route(mux, h, "GET", path, "read", http.StatusOK, func(r *http.Request, _ *authorization.Permissions) (envelope, error) {
			var result envelope
			err := readDirectory(r.Context(), s.db, func(tx *sql.Tx, d *directory) error {
				var err error
				result, err = run(r, tx, d)
				return err
			})
			return result, err
		})
	}
	read("/departments", func(r *http.Request, tx *sql.Tx, d *directory) (envelope, error) {
		revoked, err := booleanQuery(r.URL.Query(), "includeRevoked")
		if err != nil {
			return envelope{}, err
		}
		return d.listDepartments(r.Context(), tx, revoked, dialect)
	})
	read("/departments/{departmentId}/members", func(r *http.Request, tx *sql.Tx, d *directory) (envelope, error) {
		query := r.URL.Query()
		p, q, err := listInput(query, false)
		if err != nil {
			return envelope{}, err
		}
		descendants, err := booleanQuery(query, "includeDescendants")
		if err != nil {
			return envelope{}, err
		}
		peopleTotal, err := booleanQuery(query, "includePeopleTotal")
		if err != nil {
			return envelope{}, err
		}
		return d.listMembers(r.Context(), tx, r.PathValue("departmentId"), q, p, descendants, peopleTotal, dialect)
	})
	read("/members", func(r *http.Request, tx *sql.Tx, d *directory) (envelope, error) {
		query := r.URL.Query()
		p, q, err := listInput(query, false)
		if err != nil {
			return envelope{}, err
		}
		unassigned, err := booleanQuery(query, "unassigned")
		if err != nil {
			return envelope{}, err
		}
		return d.allMembers(r.Context(), tx, q, p, unassigned, dialect)
	})
	read("/search", func(r *http.Request, tx *sql.Tx, d *directory) (envelope, error) {
		q, err := searchInput(r.URL.Query(), true)
		if err != nil {
			return envelope{}, err
		}
		return d.search(r.Context(), tx, q, dialect)
	})
	read("/users/{userId}/departments", func(r *http.Request, tx *sql.Tx, d *directory) (envelope, error) {
		id := r.PathValue("userId")
		people, err := findPeople(r.Context(), tx, []string{id}, dialect)
		if err != nil {
			return envelope{}, err
		}
		if _, err = requirePerson(people, id); err != nil {
			return envelope{}, err
		}
		items := d.memberships(id)
		return envelope{Data: items, Meta: object{"total": len(items)}}, nil
	})
	s.registerWrites(mux, h)
	s.route(mux, h, "GET", "/departmentSources/{source}/options", "", http.StatusOK, s.departmentOptions)
	s.route(mux, h, "POST", "/departmentSources/{source}/resolveNames", "", http.StatusOK, s.departmentNames)
	return nil
}

type endpoint func(*http.Request, *authorization.Permissions) (envelope, error)

func (s *Service) route(mux *http.ServeMux, h *host.Host, method, path, action string, status int, run endpoint) {
	mux.HandleFunc(method+" "+prefix+path, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		permissions, err := h.Person(r)
		if err != nil {
			return err
		}
		if action != "" {
			if err = permissions.Require(r.Context(), authorization.ActionAccess("organization", action)); err != nil {
				return err
			}
		} else {
			w.Header().Set("Cache-Control", "private, no-store")
		}
		if id := r.PathValue("departmentId"); id != "" && !validUUID(id) {
			return invalid("departmentId", "Expected a UUID.")
		}
		if id := r.PathValue("userId"); id != "" && !validUser(id) {
			return invalid("userId", "Expected a user ID of 1 to 64 characters.")
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		result, err := run(r, permissions)
		if err != nil {
			return err
		}
		if status == http.StatusNoContent {
			w.WriteHeader(status)
			return nil
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		return json.NewEncoder(w).Encode(result)
	}))
}

func invalid(field, message string) error {
	return apierror.InvalidInput([]apierror.InputIssue{{Path: []any{field}, Message: message}})
}

var uuidPattern = regexp.MustCompile(`(?i)^(?:[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}|00000000-0000-0000-0000-000000000000|ffffffff-ffff-ffff-ffff-ffffffffffff)$`)

func validUUID(id string) bool { return uuidPattern.MatchString(id) }
func textLength(s string) int  { return len(utf16.Encode([]rune(s))) }
func validUser(id string) bool { return id != "" && textLength(id) <= 64 }
func validName(name string) bool {
	count := utf8.RuneCountInString(strings.TrimSpace(name))
	return count >= 1 && count <= 100
}

type optionalBool struct{ value, set bool }

func (b *optionalBool) UnmarshalJSON(raw []byte) error {
	switch string(raw) {
	case "true":
		b.value = true
	case "false":
		b.value = false
	default:
		return fmt.Errorf("expected a boolean")
	}
	b.set = true
	return nil
}

func decodeBody(r *http.Request, value any) error {
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return invalid("body", "Expected a JSON object with valid fields.")
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return invalid("body", "Expected one JSON object.")
	}
	return nil
}

func decodeWriteBody(r *http.Request, fields map[string]any) error {
	decoder := json.NewDecoder(r.Body)
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return invalid("body", "Expected a JSON object with valid fields.")
	}
	var unexpected []string
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return invalid("body", "Expected a JSON object with valid fields.")
		}
		name := key.(string)
		value, known := fields[name]
		if value == nil {
			var unused json.RawMessage
			if err := decoder.Decode(&unused); err != nil {
				return invalid("body", "Expected a JSON object with valid fields.")
			}
			if !known {
				unexpected = append(unexpected, strconv.Quote(name))
				fields[name] = nil
			}
			continue
		}
		if err := decoder.Decode(value); err != nil {
			return invalid("body", "Expected a JSON object with valid fields.")
		}
	}
	if _, err := decoder.Token(); err != nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		return invalid("body", "Expected one JSON object.")
	}
	if len(unexpected) > 0 {
		label := "Unrecognized key: "
		if len(unexpected) > 1 {
			label = "Unrecognized keys: "
		}
		return apierror.InvalidInput([]apierror.InputIssue{{Code: "unrecognized_keys", Message: label + strings.Join(unexpected, ", ")}})
	}
	return nil
}

func booleanQuery(q url.Values, key string) (bool, error) {
	if !q.Has(key) {
		return false, nil
	}
	switch q.Get(key) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, invalid(key, "Expected true or false.")
}

func boundedInt(q url.Values, key string, fallback, maxValue int) (int, error) {
	if !q.Has(key) {
		return fallback, nil
	}
	value, err := strconv.ParseFloat(strings.TrimSpace(q.Get(key)), 64)
	if err != nil || value < 1 || value > float64(maxValue) || value != float64(int(value)) {
		return 0, invalid(key, fmt.Sprintf("Expected an integer from 1 to %d.", maxValue))
	}
	return int(value), nil
}

func searchInput(q url.Values, required bool) (string, error) {
	text := strings.TrimSpace(q.Get("q"))
	if q.Has("q") || required {
		if text == "" || textLength(text) > 100 {
			return "", invalid("q", "Expected search text between 1 and 100 characters.")
		}
	}
	return strings.ToLower(text), nil
}

func listInput(query url.Values, business bool) (paging, string, error) {
	page, err := boundedInt(query, "page", 1, 1000000)
	if err != nil {
		return paging{}, "", err
	}
	size, err := boundedInt(query, "pageSize", 20, 100)
	if err != nil {
		return paging{}, "", err
	}
	if !business {
		q, err := searchInput(query, false)
		return paging{page, size}, q, err
	}
	q := strings.TrimSpace(query.Get("q"))
	if textLength(q) > 100 {
		return paging{}, "", invalid("q", "Expected at most 100 characters.")
	}
	return paging{page, size}, strings.ToLower(q), nil
}

func (s *Service) liveWrite(r *http.Request, dryRun bool, run func(*change) (any, error)) (envelope, error) {
	data, err := s.mutate(r.Context(), dryRun, run)
	return envelope{Data: data}, err
}

func (c *change) users(ids []string) (map[string]person, error) {
	return findPeople(c.ctx, c.tx, ids, c.dialect)
}

func (s *Service) registerWrites(mux *http.ServeMux, h *host.Host) {
	write := func(method, path string, status int, handler func(*http.Request) (envelope, error)) {
		s.route(mux, h, method, path, "manage", status, func(r *http.Request, _ *authorization.Permissions) (envelope, error) { return handler(r) })
	}
	write("POST", "/departments", http.StatusCreated, func(r *http.Request) (envelope, error) {
		var name string
		var parentInput json.RawMessage
		if err := decodeWriteBody(r, map[string]any{"name": &name, "parentId": &parentInput}); err != nil {
			return envelope{}, err
		}
		if !validName(name) {
			return envelope{}, invalid("name", "Expected a name between 1 and 100 characters.")
		}
		var parent *string
		if json.Unmarshal(parentInput, &parent) != nil || (parent != nil && !validUUID(*parent)) {
			return envelope{}, invalid("parentId", "Expected a UUID or null.")
		}
		locale := localeFor(r)
		return s.liveWrite(r, false, func(c *change) (any, error) {
			return c.createDepartment(name, parent, positionLabels{locale.Head, locale.Member})
		})
	})
	write("PATCH", "/departments/{departmentId}", http.StatusOK, func(r *http.Request) (envelope, error) {
		var name string
		if err := decodeWriteBody(r, map[string]any{"name": &name}); err != nil {
			return envelope{}, err
		}
		if !validName(name) {
			return envelope{}, invalid("name", "Expected a name between 1 and 100 characters.")
		}
		return s.liveWrite(r, false, func(c *change) (any, error) { return c.rename(r.PathValue("departmentId"), name) })
	})
	write("POST", "/departments/{departmentId}/move", http.StatusOK, func(r *http.Request) (envelope, error) {
		var parentID string
		if err := decodeWriteBody(r, map[string]any{"parentId": &parentID}); err != nil {
			return envelope{}, err
		}
		if !validUUID(parentID) {
			return envelope{}, invalid("parentId", "Expected a UUID.")
		}
		return s.liveWrite(r, false, func(c *change) (any, error) { return c.move(r.PathValue("departmentId"), parentID) })
	})
	write("DELETE", "/departments/{departmentId}", http.StatusNoContent, func(r *http.Request) (envelope, error) {
		return s.liveWrite(r, false, func(c *change) (any, error) { return nil, c.deleteDepartment(r.PathValue("departmentId")) })
	})
	write("POST", "/departments/{departmentId}/members", http.StatusOK, s.addMembers)
	write("PATCH", "/departments/{departmentId}/members/{userId}", http.StatusOK, s.updateMember)
	write("DELETE", "/departments/{departmentId}/members/{userId}", http.StatusNoContent, func(r *http.Request) (envelope, error) {
		id := r.PathValue("departmentId")
		return s.liveWrite(r, false, func(c *change) (any, error) {
			if _, err := c.department(id, true); err != nil {
				return nil, err
			}
			return nil, c.remove(id, r.PathValue("userId"))
		})
	})
	write("PUT", "/users/{userId}/departments", http.StatusOK, s.replaceMemberships)
	write("POST", "/members/transfer", http.StatusOK, s.transferMembers)
}

func checkUserIDs(ids []string) error {
	if len(ids) < 1 || len(ids) > 500 {
		return invalid("userIds", "Expected between 1 and 500 user IDs.")
	}
	for _, id := range ids {
		if !validUser(id) {
			return invalid("userIds", "Expected user IDs of 1 to 64 characters.")
		}
	}
	return nil
}

func (s *Service) addMembers(r *http.Request) (envelope, error) {
	var userIDs []string
	if err := decodeWriteBody(r, map[string]any{"userIds": &userIDs}); err != nil {
		return envelope{}, err
	}
	if err := checkUserIDs(userIDs); err != nil {
		return envelope{}, err
	}
	id := r.PathValue("departmentId")
	return s.liveWrite(r, false, func(c *change) (any, error) {
		if _, err := c.department(id, false); err != nil {
			return nil, err
		}
		people, err := c.users(userIDs)
		if err != nil {
			return nil, err
		}
		if err = requirePeople(people, userIDs); err != nil {
			return nil, err
		}
		if _, err = c.department(id, true); err != nil {
			return nil, err
		}
		added, skipped := []string{}, []string{}
		for _, user := range unique(userIDs) {
			created, err := c.add(id, user)
			if err != nil {
				return nil, err
			}
			if created {
				added = append(added, user)
			} else {
				skipped = append(skipped, user)
			}
		}
		return object{"added": added, "skipped": skipped}, nil
	})
}

func (s *Service) updateMember(r *http.Request) (envelope, error) {
	var isHead, isMain optionalBool
	if err := decodeWriteBody(r, map[string]any{"isHead": &isHead, "isMain": &isMain}); err != nil {
		return envelope{}, err
	}
	if isMain.set && !isMain.value {
		return envelope{}, apierror.InvalidInput([]apierror.InputIssue{{Path: []any{"isMain"}, Code: "invalid_value", Message: "Invalid input: expected true"}})
	}
	if isMain.set == isHead.set {
		return envelope{}, apierror.InvalidInput([]apierror.InputIssue{{Code: "custom", Message: "Specify either isHead or isMain."}})
	}
	id, user := r.PathValue("departmentId"), r.PathValue("userId")
	return s.liveWrite(r, false, func(c *change) (any, error) {
		people, err := c.users([]string{user})
		if err != nil {
			return nil, err
		}
		p, err := requirePerson(people, user)
		if err != nil {
			if !isHead.set || isHead.value {
				return nil, err
			}
			p = person{ID: user, Nickname: user}
		}
		if _, err = c.department(id, true); err != nil {
			return nil, err
		}
		if isHead.set {
			err = c.setHead(id, user, isHead.value)
		} else {
			err = c.setMain(id, user)
		}
		if err != nil {
			return nil, err
		}
		return c.view(p, c.members([]string{id})[user]), nil
	})
}
