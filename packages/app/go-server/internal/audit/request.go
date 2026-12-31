package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/config"
)

type Targets struct {
	Source  *Target
	Targets []Target
}

type ExecutionResult struct {
	Status                   int
	Request, Response, Value any
}

type RouteOptions struct {
	Action, Resource, OperationName string
	OperationNameI18n               *Translation
	Target                          func(*http.Request) Targets
	ResolveTargets                  func(ExecutionResult, *http.Request) Targets
	Redact                          RedactRules
	CaptureBody                     *bool
	AuthenticationAttempt           bool
}

type RouteSpec struct {
	Action, OperationID, Summary, Resource string
	Hidden                                 bool
}

// RequestOptions supplies the host's trusted proxy policy.
type RequestOptions struct {
	TrustedProxies   []netip.Prefix
	IPAddressHeaders []string
}

type serviceKey struct{}
type scopeKey struct{}

type requestService struct {
	service *Service
	options RequestOptions
}

// Middleware associates the receiver with requests before routing. Route
// declarations run around the entire matched handler, including its guards.
func (s *Service) Middleware(next http.Handler, options RequestOptions) http.Handler {
	options.TrustedProxies = append([]netip.Prefix(nil), options.TrustedProxies...)
	if options.IPAddressHeaders == nil {
		options.IPAddressHeaders = []string{"X-Forwarded-For"}
	} else {
		options.IPAddressHeaders = append([]string{}, options.IPAddressHeaders...)
	}
	value := requestService{service: s, options: options}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, active := s.activeConfig(); active {
			ctx := context.WithValue(r.Context(), serviceKey{}, value)
			r = r.WithContext(config.WithStoreAudit(ctx, s.RecordConfigChange))
		}
		next.ServeHTTP(w, r)
	})
}

// Scope holds the authenticated identity and execution result of a single route.
// Handlers populate it only after choosing a verified identity or producing a result.
type Scope struct {
	Actor Actor
	Roles []string
	Value any
}

func Observed(ctx context.Context) bool {
	_, active := ctx.Value(serviceKey{}).(requestService)
	return active
}

func ScopeFrom(ctx context.Context) *Scope {
	scope, _ := ctx.Value(scopeKey{}).(*Scope)
	return scope
}

func DescribeAudit(options RouteOptions, next http.HandlerFunc) http.HandlerFunc {
	options.Redact = mergeRules(options.Redact)
	if options.OperationNameI18n != nil {
		copy := *options.OperationNameI18n
		options.OperationNameI18n = &copy
	}
	if options.CaptureBody != nil {
		copy := *options.CaptureBody
		options.CaptureBody = &copy
	}
	return wrapRoute(next, func(*http.Request, Config) (RouteOptions, bool) { return options, true })
}

// RepositoryRoute audits generated record mutations. The handler may set
// Scope.Value to the affected record locator after the operation succeeds.
func RepositoryRoute(exposure, collection, action string, next http.HandlerFunc) http.HandlerFunc {
	var label string
	switch action {
	case "createOne":
		label = "Create a record"
	case "updateOne":
		label = "Update a record"
	case "deleteOne":
		label = "Delete a record"
	default:
		return next
	}
	capture := false
	return DescribeAudit(RouteOptions{
		Resource: exposure, Action: exposure + ":" + action, OperationName: label,
		OperationNameI18n: &Translation{Namespace: ServiceToken, Key: "audit.operations." + action},
		CaptureBody:       &capture,
		Target: func(*http.Request) Targets {
			return Targets{Targets: []Target{{Collection: collection}}}
		},
		ResolveTargets: func(result ExecutionResult, _ *http.Request) Targets {
			return Targets{Targets: []Target{{Collection: collection, Key: result.Value}}}
		},
	}, next)
}

// Detect applies inference only to visible, declared write routes whose host
// enables auto detection. An opted-out route can skip this wrapper.
func Detect(spec RouteSpec, next http.HandlerFunc) http.HandlerFunc {
	return wrapRoute(next, func(r *http.Request, config Config) (RouteOptions, bool) {
		if !config.AutoDetect || spec.Hidden || spec.OperationID == "" {
			return RouteOptions{}, false
		}
		switch r.Method {
		case http.MethodPost, http.MethodPatch, http.MethodPut, http.MethodDelete:
			return RouteOptions{Action: first(spec.Action, spec.OperationID), Resource: first(spec.Resource, r.Pattern), OperationName: spec.Summary}, true
		default:
			return RouteOptions{}, false
		}
	})
}

func wrapRoute(next http.HandlerFunc, resolve func(*http.Request, Config) (RouteOptions, bool)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host, found := r.Context().Value(serviceKey{}).(requestService)
		if !found || ScopeFrom(r.Context()) != nil {
			next(w, r)
			return
		}
		config, active := host.service.activeConfig()
		options, declared := resolve(r, config)
		if !active || !declared {
			next(w, r)
			return
		}
		started := time.Now()
		scope := &Scope{}
		r = r.WithContext(context.WithValue(r.Context(), scopeKey{}, scope))
		before := resolveTargets(host.service, func() Targets {
			if options.Target == nil {
				return Targets{}
			}
			return options.Target(r)
		}, Targets{})
		capture := captures(config.CaptureBody, options.CaptureBody)
		writer := &responseWriter{ResponseWriter: w, capture: capture}
		var body *requestBody
		if capture && r.Body != nil && jsonMedia(r.Header.Get("Content-Type")) {
			body = &requestBody{ReadCloser: r.Body, length: r.ContentLength}
			r.Body = body
		}
		completed := false
		defer func() {
			defer func() {
				if recover() != nil {
					host.service.reportProblem("Could not collect audit event.", "")
				}
			}()
			status := writer.status
			if !completed {
				status = http.StatusInternalServerError
			} else if status == 0 {
				status = http.StatusOK
			}
			success := status >= 200 && status < 400
			if success && writer.Header().Get("Idempotency-Replayed") == "true" {
				return
			}
			duration := time.Since(started).Round(time.Millisecond).Milliseconds()
			failure := !success && options.AuthenticationAttempt
			var request, response any
			if capture && !failure {
				if body != nil {
					request = body.value()
				}
				response = writer.value()
				if !success {
					response = safeError(response)
				}
			}
			targets := before
			if success && options.ResolveTargets != nil {
				targets = resolveTargets(host.service, func() Targets {
					return options.ResolveTargets(ExecutionResult{status, request, response, scope.Value}, r)
				}, before)
			}
			rules := mergeRules(config.Redact, options.Redact)
			event := Event{
				RequestID: first(writer.Header().Get(apierror.RequestIDHeader), apierror.RequestID(r)),
				Resource:  options.Resource, Action: options.Action,
				OperationName: first(strings.TrimSpace(options.OperationName), options.Action), OperationNameI18n: options.OperationNameI18n,
				Actor: Actor{Type: "anonymous"}, Roles: []string{}, Targets: make([]Target, 0, min(len(targets.Targets), 64)),
				IP: clientIP(r, host.options), UserAgent: clip(r.UserAgent(), 512),
				Outcome: "failure", Status: status, DurationMS: duration, OccurredAt: eventTime(started),
			}
			if success {
				event.Outcome = "success"
			} else if !failure && (status == http.StatusUnauthorized || status == http.StatusForbidden) {
				event.Outcome = "denied"
			}
			if !failure {
				event.Actor = host.service.resolveActor(r, scope.Actor)
				event.Roles = roleIDs(scope.Roles)
				event.Request = Snapshot(request, rules)
				if success {
					event.Response = Snapshot(response, rules)
				} else {
					event.Response = snapshot(response, rules, "error.code")
				}
			}
			clean := func(target Target) Target {
				if failure {
					target.Key = nil
				} else {
					target.Key = Snapshot(target.Key, rules)
				}
				return target
			}
			if targets.Source != nil {
				source := clean(*targets.Source)
				event.Source = &source
			}
			for _, target := range targets.Targets[:min(len(targets.Targets), 64)] {
				event.Targets = append(event.Targets, clean(target))
			}
			host.service.Record(event)
		}()
		next(writer, r)
		completed = true
	}
}

func resolveTargets(service *Service, resolve func() Targets, fallback Targets) (targets Targets) {
	targets = fallback
	defer func() {
		if recover() != nil {
			service.reportProblem("Could not resolve audit targets.", "")
		}
	}()
	resolved := resolve()
	if resolved.Source != nil || resolved.Targets != nil {
		targets = resolved
	}
	return targets
}

func captures(app, route *bool) bool {
	return (app == nil || *app) && (route == nil || *route) && (app != nil || route != nil)
}

func first(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func clip(value string, limit int) string {
	for i := range value {
		if i >= limit {
			return value[:i]
		}
	}
	return value
}

func roleIDs(values []string) []string {
	ids := make([]string, 0, min(len(values), 256))
	seen := make(map[string]bool, cap(ids))
	for _, value := range values {
		if !seen[value] {
			ids = append(ids, value)
			seen[value] = true
		}
		if len(ids) == 256 {
			break
		}
	}
	return ids
}

func clientIP(r *http.Request, options RequestOptions) string {
	peer := r.RemoteAddr
	if host, _, err := net.SplitHostPort(peer); err == nil {
		peer = host
	}
	trusted := func(address netip.Addr) bool {
		for _, prefix := range options.TrustedProxies {
			if prefix.Contains(address) || prefix.Contains(address.Unmap()) {
				return true
			}
		}
		return false
	}
	address, err := netip.ParseAddr(peer)
	if err != nil || !trusted(address) {
		return peer
	}
	for _, name := range options.IPAddressHeaders {
		chain := strings.Split(strings.Join(r.Header.Values(name), ","), ",")
		for i := len(chain) - 1; i >= 0; i-- {
			upstream, err := netip.ParseAddr(strings.TrimSpace(chain[i]))
			if err != nil || upstream.Zone() != "" {
				break
			}
			if !trusted(upstream) {
				return upstream.String()
			}
		}
	}
	return peer
}

func jsonMedia(value string) bool {
	kind, _, err := mime.ParseMediaType(value)
	return err == nil && (kind == "application/json" || strings.HasPrefix(kind, "application/") && strings.HasSuffix(kind, "+json"))
}

type buffer struct {
	data     bytes.Buffer
	overflow bool
}

func (b *buffer) add(data []byte) {
	if b.overflow {
		return
	}
	if len(data) > rawLimit-b.data.Len() {
		b.overflow = true
		b.data = bytes.Buffer{}
		return
	}
	b.data.Write(data)
}

func (b *buffer) value() any {
	if b.overflow {
		return truncated(0)
	}
	value := jsonValue(b.data.Bytes())
	switch value.(type) {
	case map[string]any, []any:
		return value
	}
	return nil
}

type requestBody struct {
	io.ReadCloser
	body   buffer
	length int64
	eof    bool
}

func (r *requestBody) Read(data []byte) (int, error) {
	n, err := r.ReadCloser.Read(data)
	if r.length <= rawLimit {
		r.body.add(data[:n])
	}
	r.eof = err == io.EOF
	return n, err
}

func (r *requestBody) value() any {
	if r.length > rawLimit {
		return truncated(int(r.length))
	}
	if r.eof || r.body.overflow || int64(r.body.data.Len()) == r.length {
		return r.body.value()
	}
	// Decode may stop after a complete JSON value on a chunked request.
	if r.length < 0 {
		return r.body.value()
	}
	return nil
}

type responseWriter struct {
	http.ResponseWriter
	status  int
	capture bool
	body    buffer
}

func (w *responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *responseWriter) WriteHeader(status int) {
	if w.status == 0 && (status >= 200 || status == http.StatusSwitchingProtocols) {
		w.recordHeader(status)
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *responseWriter) recordHeader(status int) {
	w.status = status
	w.capture = w.capture && jsonMedia(w.Header().Get("Content-Type"))
}

func (w *responseWriter) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.recordHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(data)
	if w.capture {
		w.body.add(data[:n])
	}
	return n, err
}

func (w *responseWriter) value() any { return w.body.value() }

var (
	errorStatus = regexp.MustCompile(`^[A-Z][A-Z_]{0,63}$`)
	errorReason = regexp.MustCompile(`^[A-Z0-9][A-Z0-9_]{0,127}$`)
	errorDomain = regexp.MustCompile(`^[a-z0-9][\w.-]{0,127}$`)
)

func safeError(body any) any {
	root, _ := body.(map[string]any)
	value, _ := root["error"].(map[string]any)
	code, _ := value["code"].(json.Number)
	number, _ := code.Int64()
	status, _ := value["status"].(string)
	reason, _ := value["reason"].(string)
	domain, _ := value["domain"].(string)
	if number < 400 || number > 599 || !errorStatus.MatchString(status) || !errorReason.MatchString(reason) || !errorDomain.MatchString(domain) {
		return nil
	}
	return map[string]any{"error": map[string]any{"code": code, "status": status, "reason": reason, "domain": domain}}
}

// RecordTargets describes collection mutations by route key and, when
// available, the key returned in the JSON response.
func RecordTargets(collection string, useResponse bool) (func(*http.Request) Targets, func(ExecutionResult, *http.Request) Targets) {
	target := func(r *http.Request) Targets {
		var key any
		if previous := r.PathValue("key"); previous != "" {
			key = previous
		}
		return Targets{Targets: []Target{{Collection: collection, Key: key}}}
	}
	if !useResponse {
		return target, nil
	}
	return target, func(result ExecutionResult, r *http.Request) Targets {
		targets := target(r)
		key := RecordKey(result.Response, "data", "key")
		if key == nil {
			return targets
		}
		if previous := r.PathValue("key"); previous != "" && previous != key {
			targets.Source = &Target{Collection: collection, Key: previous}
		}
		targets.Targets[0].Key = key
		return targets
	}
}

func RecordKey(value any, path ...string) any {
	for _, segment := range path {
		object, _ := value.(map[string]any)
		value = object[segment]
	}
	switch value.(type) {
	case string, json.Number, float64, int, int64:
		return value
	}
	return nil
}
