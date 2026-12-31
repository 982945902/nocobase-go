package inapp

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
)

const messagesPath = "/api/notificationInApp/messages"

// Register mounts the private inbox routes. The principal resolver authenticates
// the request and applies the application's CSRF rules for cookie writes.
func Register(mux *http.ServeMux, db *sql.DB, principal func(*http.Request) (authorization.Principal, error), _ *authorization.Service) error {
	return NewStore(db, nil).Register(mux, principal)
}

// Register mounts routes backed by this Store, sharing its realtime publisher
// with the notification channel if configured.
func (s *Store) Register(mux *http.ServeMux, principal func(*http.Request) (authorization.Principal, error)) error {
	if mux == nil || s.db == nil || principal == nil {
		return errors.New("in-app notification routes require a router, database, and principal resolver")
	}
	mount := func(pattern string, handler func(http.ResponseWriter, *http.Request, string) error) {
		mux.HandleFunc(pattern, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			owner, err := principal(r)
			if err != nil {
				return err
			}
			if owner.Type != authorization.UserPrincipal || owner.ID == "" {
				return inboxError(r, apierror.Unauthenticated, "IN_APP_NOTIFICATION_AUTHENTICATION_REQUIRED", authenticationRequired, "")
			}
			return handler(w, r, owner.ID)
		}))
	}
	mount("GET "+messagesPath, s.listMessages)
	mount("GET "+messagesPath+"/unreadCount", s.unreadCount)
	mount("POST "+messagesPath+"/markAllRead", s.markAllRead)
	mount("POST "+messagesPath+"/{messageId}/markRead", s.setRead(true))
	mount("POST "+messagesPath+"/{messageId}/markUnread", s.setRead(false))
	mount("DELETE "+messagesPath+"/{messageId}", s.deleteMessage)
	return nil
}

type response[T any] struct {
	Data T `json:"data"`
}

func (s *Store) listMessages(w http.ResponseWriter, r *http.Request, userID string) error {
	query := queryParams(r)
	pageSize := 20
	var issues []apierror.InputIssue
	switch values := query["pageSize"]; len(values) {
	case 0:
	case 1:
		size, code, description := parsePageSize(values[0])
		pageSize = size
		if code != "" {
			issues = append(issues, issue("pageSize", code, description))
		}
	default:
		issues = append(issues, issue("pageSize", "invalid_type", "Invalid input: expected number, received NaN"))
	}
	token := query.Get("pageToken")
	issues = validateTextLength(issues, "pageToken", query["pageToken"], 2048)
	unreadOnly := query.Get("unreadOnly")
	if invalidBoolean(query["unreadOnly"]) {
		issues = append(issues, booleanIssue("unreadOnly"))
	}
	category := query.Get("category")
	issues = validateTextLength(issues, "category", query["category"], 100)
	if len(issues) > 0 {
		return apierror.InvalidInput(issues)
	}
	var before *Cursor
	if token != "" {
		before = decodeCursor(token)
		if before == nil {
			return inboxError(r, apierror.InvalidArgument, "IN_APP_NOTIFICATION_INVALID_PAGE_TOKEN", invalidPageToken, "pageToken")
		}
	}
	items, err := s.List(r.Context(), userID, ListOptions{UnreadOnly: unreadOnly == "true", Category: category, Limit: pageSize + 1, Before: before})
	if err != nil {
		return err
	}
	meta := struct {
		NextPageToken string `json:"nextPageToken,omitempty"`
	}{}
	if len(items) > pageSize {
		items = items[:pageSize]
		last := items[pageSize-1]
		encoded, err := json.Marshal(Cursor{CreatedAt: last.CreatedAt, ID: last.ID})
		if err != nil {
			return err
		}
		meta.NextPageToken = base64.RawURLEncoding.EncodeToString(encoded)
	}
	return writeJSON(w, struct {
		response[[]Item]
		Meta any `json:"meta"`
	}{response[[]Item]{items}, meta})
}

func (s *Store) unreadCount(w http.ResponseWriter, r *http.Request, userID string) error {
	query := queryParams(r)
	byCategory := query.Get("byCategory")
	if invalidBoolean(query["byCategory"]) {
		return apierror.InvalidInput([]apierror.InputIssue{booleanIssue("byCategory")})
	}
	if byCategory == "true" {
		categories, err := s.CountUnreadByCategory(r.Context(), userID)
		if err != nil {
			return err
		}
		total := 0
		for _, category := range categories {
			total += category.Count
		}
		return writeJSON(w, response[any]{struct {
			Count      int             `json:"count"`
			Categories []CategoryCount `json:"categories"`
		}{total, categories}})
	}
	count, err := s.CountUnread(r.Context(), userID)
	if err != nil {
		return err
	}
	return writeJSON(w, response[any]{struct {
		Count int `json:"count"`
	}{count}})
}

func (s *Store) markAllRead(w http.ResponseWriter, r *http.Request, userID string) error {
	updated, err := s.MarkAllRead(r.Context(), userID)
	if err != nil {
		return err
	}
	return writeJSON(w, response[any]{struct {
		Updated int64 `json:"updated"`
	}{updated}})
}

func (s *Store) setRead(read bool) func(http.ResponseWriter, *http.Request, string) error {
	return func(w http.ResponseWriter, r *http.Request, userID string) error {
		item, err := s.SetRead(r.Context(), userID, r.PathValue("messageId"), read)
		if errors.Is(err, sql.ErrNoRows) {
			return messageNotFound(r)
		}
		if err != nil {
			return err
		}
		return writeJSON(w, response[Item]{item})
	}
}

func (s *Store) deleteMessage(w http.ResponseWriter, r *http.Request, userID string) error {
	err := s.Delete(r.Context(), userID, r.PathValue("messageId"))
	if errors.Is(err, sql.ErrNoRows) {
		return messageNotFound(r)
	}
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func writeJSON(w http.ResponseWriter, data any) error {
	body, err := json.Marshal(data)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
	return nil
}

func decodeCursor(token string) *Cursor {
	// Node's Buffer accepts either Base64 alphabet, skips nonalphabet characters,
	// and stops at padding. A trailing sextet by itself yields no byte.
	token, _, _ = strings.Cut(token, "=")
	token = strings.Map(func(ch rune) rune {
		switch {
		case ch == '+':
			return '-'
		case ch == '/':
			return '_'
		case ch >= 'A' && ch <= 'Z', ch >= 'a' && ch <= 'z', ch >= '0' && ch <= '9', ch == '-', ch == '_':
			return ch
		default:
			return -1
		}
	}, token)
	if len(token)%4 == 1 {
		token = token[:len(token)-1]
	}
	payload, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		return nil
	}
	var cursor Cursor
	if json.Unmarshal(fields["createdAt"], &cursor.CreatedAt) != nil || json.Unmarshal(fields["id"], &cursor.ID) != nil || cursor.ID == "" {
		return nil
	}
	timestamp, err := time.Parse(timestampLayout, cursor.CreatedAt)
	if err != nil || timestamp.Format(timestampLayout) != cursor.CreatedAt {
		return nil
	}
	return &cursor
}

func issue(field, code, description string) apierror.InputIssue {
	return apierror.InputIssue{Path: []any{field}, Message: description, Code: code}
}

func booleanIssue(field string) apierror.InputIssue {
	return issue(field, "invalid_value", `Invalid option: expected one of "true"|"false"`)
}

func queryParams(r *http.Request) url.Values {
	// A literal semicolon belongs to the value in the original URL query parser.
	params, _ := url.ParseQuery(strings.ReplaceAll(r.URL.RawQuery, ";", "%3B"))
	return params
}

func invalidBoolean(values []string) bool {
	return len(values) > 1 || len(values) == 1 && values[0] != "true" && values[0] != "false"
}

func validateTextLength(issues []apierror.InputIssue, field string, values []string, max int) []apierror.InputIssue {
	switch len(values) {
	case 0:
		return issues
	case 1:
	default:
		return append(issues, issue(field, "invalid_type", "Invalid input: expected string, received array"))
	}
	value := values[0]
	if value == "" {
		return append(issues, issue(field, "too_small", "Too small: expected string to have >=1 characters"))
	}
	if utf16Length(value) > max {
		return append(issues, issue(field, "too_big", "Too big: expected string to have <="+strconv.Itoa(max)+" characters"))
	}
	return issues
}

func utf16Length(value string) int {
	count := 0
	for _, ch := range value {
		count += utf16.RuneLen(ch)
	}
	return count
}
