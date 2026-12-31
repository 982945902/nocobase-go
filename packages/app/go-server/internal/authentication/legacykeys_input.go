package authentication

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var legacyKeyPrefix = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

type legacyKeyInput struct {
	id, configID, sortBy, direction      string
	name, prefix, userID, organizationID *string
	enabled                              *bool
	expiresIn                            *float64
	hasExpiration, serverOnly            bool
	metadata                             json.RawMessage
	limit, offset                        *int64
}

func legacyInvalidInput(field string) error {
	return legacyKeyError{400, "VALIDATION_ERROR", "Invalid input: " + field}
}

func readLegacyKeyInput(w http.ResponseWriter, r *http.Request, action string) (legacyKeyInput, error) {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return readLegacyKeyQuery(r.URL.Query(), action)
	}
	body, err := legacyKeyBody(w, r)
	if err != nil {
		return legacyKeyInput{}, err
	}
	return parseLegacyKeyBody(body, action)
}

func readLegacyKeyQuery(query url.Values, action string) (legacyKeyInput, error) {
	input := legacyKeyInput{configID: query.Get("configId")}
	if action == "get" {
		if !query.Has("id") {
			return input, legacyKeyError{400, "VALIDATION_ERROR", "[query.id] Invalid input: expected string, received undefined"}
		}
		input.id = query.Get("id")
		return input, nil
	}
	if query.Has("organizationId") {
		organizationID := query.Get("organizationId")
		input.organizationID = &organizationID
	}
	input.sortBy = query.Get("sortBy")
	input.direction = query.Get("sortDirection")
	if query.Has("sortDirection") && input.direction != "asc" && input.direction != "desc" {
		return input, legacyInvalidInput("sortDirection")
	}
	for _, page := range []struct {
		key string
		dst **int64
	}{{"limit", &input.limit}, {"offset", &input.offset}} {
		if !query.Has(page.key) {
			continue
		}
		value := strings.TrimSpace(query.Get(page.key))
		var count float64
		var err error
		if value != "" {
			count, err = strconv.ParseFloat(value, 64)
		}
		if err != nil || count < 0 || count != math.Trunc(count) || count > 9007199254740991 {
			return input, legacyInvalidInput(page.key)
		}
		n := int64(count)
		*page.dst = &n
	}
	return input, nil
}

func legacyKeyBody(w http.ResponseWriter, r *http.Request) (map[string]json.RawMessage, error) {
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	var body map[string]json.RawMessage
	switch {
	case mediaType == "application/json" || strings.HasPrefix(mediaType, "application/") && strings.HasSuffix(mediaType, "+json"):
		decoder := json.NewDecoder(r.Body)
		if err := decoder.Decode(&body); err != nil {
			return nil, legacyKeyError{400, "BAD_REQUEST", "Invalid JSON in request body"}
		}
		if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
			return nil, legacyKeyError{400, "BAD_REQUEST", "Invalid JSON in request body"}
		}
	case mediaType == "application/x-www-form-urlencoded" || mediaType == "multipart/form-data":
		var err error
		if mediaType == "multipart/form-data" {
			err = r.ParseMultipartForm(64 * 1024)
			if r.MultipartForm != nil {
				defer r.MultipartForm.RemoveAll()
			}
		} else {
			err = r.ParseForm()
		}
		if err != nil {
			return nil, legacyInvalidInput("body")
		}
		body = make(map[string]json.RawMessage, len(r.PostForm))
		for key, values := range r.PostForm {
			body[key], _ = json.Marshal(values[len(values)-1])
		}
	}
	if body == nil {
		return nil, legacyInvalidInput("body")
	}
	return body, nil
}

func parseLegacyKeyBody(body map[string]json.RawMessage, action string) (legacyKeyInput, error) {
	var input legacyKeyInput
	var keyID, configID *string
	type stringField struct {
		name string
		dst  **string
	}
	fields := []stringField{{"configId", &configID}}
	if action != "create" {
		fields = append(fields, stringField{"keyId", &keyID})
	}
	if action != "delete" {
		fields = append(fields, stringField{"name", &input.name})
	}
	if action == "create" {
		fields = append(fields, stringField{"prefix", &input.prefix})
	}
	for _, field := range fields {
		if raw := body[field.name]; raw != nil && (json.Unmarshal(raw, field.dst) != nil || *field.dst == nil) {
			return input, legacyInvalidInput(field.name)
		}
	}
	if configID != nil {
		input.configID = *configID
	}
	if action != "create" {
		if keyID == nil {
			return input, legacyInvalidInput("keyId")
		}
		input.id = *keyID
	}
	if action == "delete" {
		return input, nil
	}
	if input.prefix != nil && !legacyKeyPrefix.MatchString(*input.prefix) {
		return input, legacyInvalidInput("prefix")
	}
	if raw := body["userId"]; raw != nil {
		var value string
		if raw[0] != '"' {
			value = string(raw)
		} else if err := json.Unmarshal(raw, &value); err != nil {
			return input, legacyInvalidInput("userId")
		}
		input.userID = &value
	}
	if raw := body["expiresIn"]; raw != nil {
		input.hasExpiration = true
		if err := json.Unmarshal(raw, &input.expiresIn); err != nil || input.expiresIn != nil && *input.expiresIn < 1 {
			return input, legacyInvalidInput("expiresIn")
		}
	}
	if raw := body["enabled"]; action == "update" && raw != nil {
		if err := json.Unmarshal(raw, &input.enabled); err != nil || input.enabled == nil {
			return input, legacyInvalidInput("enabled")
		}
	}
	input.metadata = body["metadata"]
	return input, input.checkServerFields(body, action)
}

func (input *legacyKeyInput) checkServerFields(body map[string]json.RawMessage, action string) error {
	for _, field := range []string{"remaining", "refillAmount", "refillInterval", "rateLimitMax", "rateLimitTimeWindow"} {
		raw := body[field]
		if raw == nil || action == "create" && field == "remaining" && string(raw) == "null" {
			continue
		}
		var value *float64
		if json.Unmarshal(raw, &value) != nil || value == nil {
			return legacyInvalidInput(field)
		}
		if field == "remaining" && (*value < 0 || action == "update" && *value < 1) || action == "create" && field == "refillAmount" && *value < 1 {
			return legacyInvalidInput(field)
		}
		input.serverOnly = true
	}
	if raw := body["rateLimitEnabled"]; raw != nil {
		var value *bool
		if json.Unmarshal(raw, &value) != nil || value == nil {
			return legacyInvalidInput("rateLimitEnabled")
		}
		input.serverOnly = true
	}
	if raw := body["permissions"]; raw != nil {
		var value map[string]*[]*string
		if json.Unmarshal(raw, &value) != nil || value == nil && action == "create" {
			return legacyInvalidInput("permissions")
		}
		for _, actions := range value {
			if actions == nil {
				return legacyInvalidInput("permissions")
			}
			for _, action := range *actions {
				if action == nil {
					return legacyInvalidInput("permissions")
				}
			}
		}
		input.serverOnly = true
	}
	return nil
}

func (input legacyKeyInput) expiration(now time.Time) (*timestamp, error) {
	if input.expiresIn == nil {
		return nil, nil
	}
	seconds := *input.expiresIn
	switch {
	case seconds < 86400:
		return nil, legacyKeyError{400, "EXPIRES_IN_IS_TOO_SMALL", "The expiresIn is smaller than the predefined minimum value."}
	case seconds > 365*86400:
		return nil, legacyKeyError{400, "EXPIRES_IN_IS_TOO_LARGE", "The expiresIn is larger than the predefined maximum value."}
	}
	return &timestamp{now.Add(time.Duration(seconds * float64(time.Second)))}, nil
}

func (input legacyKeyInput) validateCreate(now time.Time) (*timestamp, error) {
	if input.serverOnly {
		return nil, legacyServerOnly
	}
	if input.userID != nil {
		return nil, legacyUnauthorized
	}
	if !legacyFalsyJSON(input.metadata) {
		return nil, legacyKeyError{400, "METADATA_DISABLED", "Metadata is disabled."}
	}
	expires, err := input.expiration(now)
	if err != nil {
		return nil, err
	}
	if input.prefix != nil && len(*input.prefix) > 32 {
		return nil, legacyKeyError{400, "INVALID_PREFIX_LENGTH", "The prefix length is either too large or too small."}
	}
	if input.name == nil || *input.name == "" {
		return nil, legacyKeyError{400, "NAME_REQUIRED", "API Key name is required."}
	}
	if passwordLength(*input.name) > 100 {
		return nil, legacyNameLength
	}
	return expires, nil
}

func legacyFalsyJSON(value json.RawMessage) bool {
	if value == nil {
		return true
	}
	switch string(value) {
	case "null", "false", `""`:
		return true
	}
	number, err := strconv.ParseFloat(string(value), 64)
	return err == nil && number == 0
}

func (input legacyKeyInput) sortClause() (string, error) {
	if input.sortBy == "" {
		return "", nil
	}
	field, ok := legacyKeySortFields[input.sortBy]
	if !ok {
		return "", fmt.Errorf("unknown API key sort field %q", input.sortBy)
	}
	if input.direction == "desc" {
		return " ORDER BY " + field + " DESC", nil
	}
	return " ORDER BY " + field + " ASC", nil
}
