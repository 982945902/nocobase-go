package repoinput

import "fmt"

// InputError describes an HTTP request envelope rejected by the repository route.
type InputError struct {
	Status     string
	Reason     string
	Domain     string
	HTTPStatus int
	Message    string
}

func (e *InputError) Error() string { return e.Message }

func (e *InputError) APIErrorFields() (status, reason, domain string, httpStatus int) {
	return e.Status, e.Reason, e.Domain, e.HTTPStatus
}

func inputError(httpStatus int, reason, message string) *InputError {
	return &InputError{Status: "INVALID_ARGUMENT", Reason: reason, Domain: "app", HTTPStatus: httpStatus, Message: message}
}

// RepositoryError describes an input or execution error raised by the data layer.
type RepositoryError struct {
	Code       string
	Message    string
	Path       []any
	Collection string
	Field      string
	Relation   string
	Retryable  bool
	Details    map[string]any
	Cause      error
}

func (e *RepositoryError) Error() string { return e.Message }
func (e *RepositoryError) Unwrap() error { return e.Cause }

func (e *RepositoryError) Status() string {
	switch e.Code {
	case "FIELD_NOT_FOUND", "FIELD_CAPABILITY_NOT_SUPPORTED", "FIELD_NOT_WRITABLE", "RELATION_NOT_FOUND",
		"READ_ONLY_COLLECTION", "INVALID_AST", "INVALID_CONTEXT", "INVALID_FILTER", "INVALID_PAGINATION",
		"INVALID_SELECT", "INVALID_SORT", "INVALID_AGGREGATE", "INVALID_GROUP_BY", "INVALID_DISTINCT", "INVALID_STREAM",
		"INVALID_MUTATION", "INVALID_UNIQUE_SELECTOR", "VARIABLE_NOT_FOUND", "MUTATION_LIMIT_EXCEEDED",
		"RELATION_TARGET_NOT_FOUND", "RELATION_ACTION_NOT_ALLOWED":
		return "INVALID_ARGUMENT"
	case "READ_FORBIDDEN", "FIELD_READ_FORBIDDEN", "RELATION_READ_FORBIDDEN", "SCOPE_VIOLATION", "WRITE_FORBIDDEN",
		"FIELD_WRITE_FORBIDDEN", "RELATION_WRITE_FORBIDDEN":
		return "PERMISSION_DENIED"
	case "RECORD_NOT_FOUND":
		return "NOT_FOUND"
	case "VERSION_CONFLICT", "MULTIPLE_RECORDS_MATCHED", "MULTIPLE_RELATION_TARGETS_MATCHED", "RELATION_UPSERT_TARGET_OUTSIDE_SCOPE",
		"RECORD_OUTSIDE_SCOPE", "RELATION_REASSIGNMENT_REQUIRED":
		return "ABORTED"
	default:
		return "INTERNAL"
	}
}

func (e *RepositoryError) RepositoryErrorFields() (status, reason string, path []any, details map[string]any) {
	return e.Status(), e.Code, e.Path, e.Details
}

func problem(code string, collection *Collection, path []any, format string, args ...any) *RepositoryError {
	e := &RepositoryError{Code: code, Path: path, Message: fmt.Sprintf(format, args...)}
	if collection != nil {
		e.Collection = collection.Name
	}
	return e
}

func at(path []any, segments ...any) []any {
	return append(path[:len(path):len(path)], segments...)
}
