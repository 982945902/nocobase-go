// Package apierror defines the standard error response for API routes.
package apierror

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// Status is the canonical error category exposed to API clients.
type Status string

const (
	InvalidArgument    Status = "INVALID_ARGUMENT"
	FailedPrecondition Status = "FAILED_PRECONDITION"
	OutOfRange         Status = "OUT_OF_RANGE"
	Unauthenticated    Status = "UNAUTHENTICATED"
	PermissionDenied   Status = "PERMISSION_DENIED"
	NotFoundStatus     Status = "NOT_FOUND"
	AlreadyExists      Status = "ALREADY_EXISTS"
	Aborted            Status = "ABORTED"
	ResourceExhausted  Status = "RESOURCE_EXHAUSTED"
	Internal           Status = "INTERNAL"
	Unimplemented      Status = "UNIMPLEMENTED"
	Unavailable        Status = "UNAVAILABLE"
	DeadlineExceeded   Status = "DEADLINE_EXCEEDED"

	AppDomain = "app"
)

var statusCodes = map[Status]int{
	InvalidArgument:    http.StatusBadRequest,
	FailedPrecondition: http.StatusBadRequest,
	OutOfRange:         http.StatusBadRequest,
	Unauthenticated:    http.StatusUnauthorized,
	PermissionDenied:   http.StatusForbidden,
	NotFoundStatus:     http.StatusNotFound,
	AlreadyExists:      http.StatusConflict,
	Aborted:            http.StatusConflict,
	ResourceExhausted:  http.StatusTooManyRequests,
	Internal:           http.StatusInternalServerError,
	Unimplemented:      http.StatusNotImplemented,
	Unavailable:        http.StatusServiceUnavailable,
	DeadlineExceeded:   http.StatusGatewayTimeout,
}

// StatusFromHTTP returns the canonical category for a bare HTTP error status.
func StatusFromHTTP(code int) Status {
	switch code {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType:
		return InvalidArgument
	case http.StatusUnauthorized:
		return Unauthenticated
	case http.StatusForbidden:
		return PermissionDenied
	case http.StatusNotFound:
		return NotFoundStatus
	case http.StatusConflict:
		return Aborted
	case http.StatusTooManyRequests:
		return ResourceExhausted
	case http.StatusNotImplemented:
		return Unimplemented
	case http.StatusServiceUnavailable:
		return Unavailable
	case http.StatusGatewayTimeout:
		return DeadlineExceeded
	default:
		if code >= 500 {
			return Internal
		}
		return FailedPrecondition
	}
}

// LocalizedMessage is user-facing text translated by the route.
type LocalizedMessage struct {
	Locale  string `json:"locale"`
	Message string `json:"message"`
}

type FieldViolation struct {
	Field       string `json:"field"`
	Description string `json:"description"`
	Reason      string `json:"reason,omitempty"`
	Row         *int   `json:"row,omitempty"`
}

type Options struct {
	Status           Status
	Reason           string
	Domain           string
	Message          string
	LocalizedMessage *LocalizedMessage
	FieldViolations  []FieldViolation
	Metadata         map[string]any
	// HTTPStatus overrides the canonical code for protocol-specific responses.
	HTTPStatus int
	Cause      error
}

type Error struct {
	options Options
	code    int
}

func New(options Options) *Error {
	code := statusCodes[options.Status]
	if code == 0 {
		return internalError(options.Cause)
	}
	if options.HTTPStatus >= 400 && options.HTTPStatus <= 599 {
		code = options.HTTPStatus
	}
	return &Error{options: options, code: code}
}

func (e *Error) Error() string   { return e.options.Message }
func (e *Error) Unwrap() error   { return e.options.Cause }
func (e *Error) HTTPStatus() int { return e.code }

// NewHTTP creates an explicit HTTP failure, including intentionally public 5xx errors.
func NewHTTP(code int, message string) *Error {
	if code < 400 || code > 599 {
		return internalError(nil)
	}
	if message == "" {
		message = fmt.Sprintf("Request failed with status %d.", code)
	}
	return New(Options{
		Status: StatusFromHTTP(code), Reason: httpReason(code), Domain: AppDomain,
		Message: message, HTTPStatus: code,
	})
}

type Payload struct {
	Code             int               `json:"code"`
	Status           Status            `json:"status"`
	Reason           string            `json:"reason"`
	Domain           string            `json:"domain"`
	Message          string            `json:"message"`
	LocalizedMessage *LocalizedMessage `json:"localizedMessage,omitempty"`
	FieldViolations  []FieldViolation  `json:"fieldViolations,omitempty"`
	Metadata         map[string]any    `json:"metadata,omitzero"`
	RequestID        string            `json:"requestId,omitempty"`
}

type Body struct {
	Error Payload `json:"error"`
}

func (e *Error) Payload(requestID string) Payload {
	options := &e.options
	return Payload{
		Code: e.code, Status: options.Status, Reason: options.Reason, Domain: options.Domain,
		Message: options.Message, LocalizedMessage: options.LocalizedMessage,
		FieldViolations: options.FieldViolations, Metadata: options.Metadata, RequestID: requestID,
	}
}

// PublicError lets other packages describe a deliberately public standard error.
// HTTPStatus may be zero to select the canonical status code.
type PublicError interface {
	error
	APIErrorFields() (status, reason, domain string, httpStatus int)
}

// StatusError is recognized for 4xx statuses. Optional ErrorReason and
// ErrorDomain methods supply plugin-specific wire fields.
type StatusError interface {
	error
	HTTPStatus() int
}

// RepositoryError describes a repository refusal without importing the repository.
type RepositoryError interface {
	error
	RepositoryErrorFields() (status, reason string, path []any, details map[string]any)
}

// Recognize returns the standard form of an explicitly public error or nil.
func Recognize(err error) *Error {
	var api *Error
	if errors.As(err, &api) {
		if api == nil || api.code == 0 {
			return nil
		}
		return api
	}
	var repo RepositoryError
	if errors.As(err, &repo) {
		status, reason, path, details := repo.RepositoryErrorFields()
		category := Status(status)
		if category == Internal || statusCodes[category] == 0 {
			return nil
		}
		options := Options{Status: category, Reason: reason, Domain: AppDomain, Message: repo.Error(), Cause: err}
		if path != nil || details != nil {
			options.Metadata = make(map[string]any, 2)
			if path != nil {
				options.Metadata["path"] = path
			}
			if details != nil {
				options.Metadata["details"] = details
			}
		}
		if category == InvalidArgument {
			if field := fieldPath(path); field != "" {
				options.FieldViolations = []FieldViolation{{Field: field, Description: options.Message, Reason: reason}}
			}
		}
		return New(options)
	}
	var public PublicError
	if errors.As(err, &public) {
		status, reason, domain, code := public.APIErrorFields()
		return New(Options{
			Status: Status(status), Reason: reason, Domain: domain, Message: public.Error(), HTTPStatus: code, Cause: err,
		})
	}
	var protocol StatusError
	if errors.As(err, &protocol) {
		code := protocol.HTTPStatus()
		if code < 400 || code >= 500 {
			return nil
		}
		reason, domain := httpReason(code), AppDomain
		if named, ok := protocol.(interface{ ErrorReason() string }); ok {
			reason = named.ErrorReason()
		}
		if named, ok := protocol.(interface{ ErrorDomain() string }); ok {
			domain = named.ErrorDomain()
		}
		return New(Options{
			Status: StatusFromHTTP(code), Reason: reason, Domain: domain, Message: protocol.Error(), HTTPStatus: code, Cause: err,
		})
	}
	return nil
}

// ToError renders unrecognized errors opaque while retaining their cause for callers.
func ToError(err error) *Error {
	if known := Recognize(err); known != nil {
		return known
	}
	return internalError(err)
}

func internalError(cause error) *Error {
	return &Error{options: Options{
		Status: Internal, Reason: "INTERNAL_ERROR", Domain: AppDomain,
		Message: "Internal server error.", Cause: cause,
	}, code: http.StatusInternalServerError}
}

func httpReason(code int) string {
	return "HTTP_" + strconv.Itoa(code)
}

// PathKey represents a Standard Schema path segment carrying a key.
type PathKey struct{ Key any }

type InputIssue struct {
	Path    []any
	Message string
	Code    string
}

// InvalidInput creates the validation error shared by API input validators.
func InvalidInput(issues []InputIssue) *Error {
	var violations []FieldViolation
	if len(issues) > 0 {
		violations = make([]FieldViolation, len(issues))
		for index, issue := range issues {
			violations[index] = FieldViolation{Field: fieldPath(issue.Path), Description: issue.Message, Reason: issue.Code}
		}
	}
	return New(Options{
		Status: InvalidArgument, Reason: "INVALID_INPUT", Domain: AppDomain,
		Message: "The request contains invalid fields.", FieldViolations: violations,
	})
}

func fieldPath(path []any) string {
	var field strings.Builder
	for index, segment := range path {
		if index > 0 {
			field.WriteByte('.')
		}
		if keyed, ok := segment.(PathKey); ok {
			segment = keyed.Key
		}
		switch value := segment.(type) {
		case string:
			field.WriteString(value)
		case nil:
			field.WriteString("null")
		default:
			fmt.Fprint(&field, value)
		}
	}
	return field.String()
}
