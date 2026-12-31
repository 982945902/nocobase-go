// Package reporouter exposes explicitly configured collection actions over HTTP.
package reporouter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/audit"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/drive"
	"nocobase.local/server/internal/repoinput"
)

const bodyLimit = 1 << 20
const streamMediaType = "application/x-ndjson"

var exposureName = regexp.MustCompile(`^[a-z][a-zA-Z0-9]*$`)

type ActionOptions struct {
	// MaxLimit sets the default and maximum page size for findMany. Zero uses 100.
	MaxLimit int64
}

type Exposure struct {
	Name, Collection, Connection string
	Actions                      map[repoinput.Action]ActionOptions
	File                         *FileExposure
	Policy                       *Policy
	PolicyFor                    func(context.Context, any) (ResolvedPolicy, error)
	// StaticPolicyDigest identifies the original policy for receipts from a compiled route.
	StaticPolicyDigest string
}

// ResolvedPolicy is the policy for an authenticated request. Digest optionally
// identifies its normalized source policy for operation receipts.
type ResolvedPolicy struct {
	Policy Policy
	Digest string
}

// Target identifies the exact exposure and repository action a middleware is authorizing.
type Target struct {
	Repository, Collection, Connection string
	Action                             repoinput.Action
}

type Options struct {
	Exposures      []Exposure
	Files          *drive.Service
	PublicBasePath string
	Resolve        func(connection, logicalCollection string) (*collection.Collection, error)
	Principal      func(*http.Request) (any, error)
	// Wrap can install host authentication or authorization on each configured route.
	Wrap        func(Target, http.Handler) http.Handler
	Idempotency *Idempotency
}

// Constraint intersects a host-granted policy with the policy for this request.
// All target fields must match the route before any action is run.
type Constraint struct {
	Target Target
	Policy Policy
}

type constraintsKey struct{}

// WithConstraint adds a server-owned constraint for downstream repository routes.
func WithConstraint(ctx context.Context, constraint Constraint) context.Context {
	current, _ := ctx.Value(constraintsKey{}).([]Constraint)
	return context.WithValue(ctx, constraintsKey{}, append(slices.Clone(current), constraint))
}

type endpoint struct {
	target             Target
	repository         *collection.Collection
	maxLimit           int64
	policy             Policy
	policyFor          func(context.Context, any) (ResolvedPolicy, error)
	principal          func(*http.Request) (any, error)
	idempotency        *Idempotency
	staticPolicyDigest string
	file               *fileBinding
}

// Register validates the exposure configuration and mounts literal POST routes
// under /api. The host supplies the collection resolver and owns middleware.
func Register(mux *http.ServeMux, options Options) error {
	if mux == nil {
		return fmt.Errorf("repository routes require a ServeMux")
	}
	var idempotency *Idempotency
	if options.Idempotency != nil {
		if options.Idempotency.Principal == nil {
			return fmt.Errorf("repository idempotency requires a principal resolver")
		}
		copy := *options.Idempotency
		idempotency = &copy
	}
	seen := make(map[string]bool, len(options.Exposures))
	endpoints := make([]endpoint, 0)
	var files []endpoint
	for _, exposure := range options.Exposures {
		name := exposure.Name
		if !exposureName.MatchString(name) || name == "auth" || name == "healthz" || name == "swagger" {
			return fmt.Errorf("invalid or reserved repository API exposure %q", name)
		}
		if seen[name] {
			return fmt.Errorf("repository API exposure %q is declared more than once", name)
		}
		seen[name] = true
		if (exposure.Policy == nil) == (exposure.PolicyFor == nil) {
			return fmt.Errorf("repository API exposure %q requires exactly one policy", name)
		}
		if exposure.StaticPolicyDigest != "" && exposure.Policy == nil {
			return fmt.Errorf("repository API exposure %q requires a static policy for its receipt digest", name)
		}
		if exposure.PolicyFor != nil && options.Principal == nil {
			return fmt.Errorf("repository API exposure %q requires a principal resolver", name)
		}
		if exposure.Actions == nil {
			return fmt.Errorf("repository API exposure %q requires an explicit action map", name)
		}
		logical := exposure.Collection
		if logical == "" {
			logical = name
		}
		actions := slices.Sorted(maps.Keys(exposure.Actions))
		for _, action := range actions {
			maxLimit := exposure.Actions[action].MaxLimit
			if !action.Valid() || action != repoinput.FindMany && maxLimit != 0 {
				return fmt.Errorf("invalid configuration for repository API action %q", action)
			}
			if maxLimit < 0 || maxLimit > 9007199254740991 {
				return fmt.Errorf("repository API maxLimit must be a positive safe integer")
			}
		}
		if len(exposure.Actions) == 0 && exposure.File == nil {
			continue
		}
		if options.Resolve == nil {
			return fmt.Errorf("repository routes require a collection resolver")
		}
		repository, err := options.Resolve(exposure.Connection, logical)
		if err != nil {
			return fmt.Errorf("resolving repository API exposure %q: %w", name, err)
		}
		if repository == nil || repository.Name != logical {
			return fmt.Errorf("repository API exposure %q could not resolve collection %q", name, logical)
		}
		var policy Policy
		if exposure.Policy != nil {
			policy, err = bindPolicy(repository, *exposure.Policy, false)
			if err != nil {
				return fmt.Errorf("binding repository API exposure %q: %w", name, err)
			}
		}
		base := endpoint{
			target:     Target{Repository: name, Collection: logical, Connection: exposure.Connection},
			repository: repository, policy: policy, policyFor: exposure.PolicyFor,
			principal: options.Principal, idempotency: idempotency, staticPolicyDigest: exposure.StaticPolicyDigest,
		}
		if exposure.File != nil {
			if err := base.bindFile(options, exposure.File, files); err != nil {
				return fmt.Errorf("file repository %q: %w", name, err)
			}
			files = append(files, base)
		}
		for _, action := range actions {
			e := base
			e.target.Action, e.maxLimit = action, exposure.Actions[action].MaxLimit
			path := e.path()
			_, pattern := mux.Handler(&http.Request{Method: http.MethodPost, URL: &url.URL{Path: path}})
			if pattern == http.MethodPost+" "+path {
				return fmt.Errorf("repository API route %q is already registered", path)
			}
			endpoints = append(endpoints, e)
		}
	}
	paths := make([]string, len(files))
	for i, e := range files {
		paths[i] = e.file.path
	}
	for _, e := range files {
		e.file.accessPaths = paths
		if err := e.mountFiles(mux, options); err != nil {
			return err
		}
	}
	for _, e := range endpoints {
		var handler http.Handler = apierror.HandlerFunc(e.handle)
		if options.Wrap != nil {
			handler = options.Wrap(e.target, handler)
		}
		mux.HandleFunc(http.MethodPost+" "+e.path(), audit.RepositoryRoute(e.target.Repository, e.target.Collection, string(e.target.Action), handler.ServeHTTP))
	}
	return nil
}

func (e endpoint) path() string { return "/api/" + e.target.Repository + "/" + string(e.target.Action) }

func (e endpoint) resolvePolicy(r *http.Request) (ResolvedPolicy, error) {
	policy, digest := e.policy, e.staticPolicyDigest
	if e.policyFor != nil {
		principal, err := e.principal(r)
		if err != nil {
			return ResolvedPolicy{}, err
		}
		if nilPrincipal(principal) {
			return ResolvedPolicy{}, routeError(403, "PRINCIPAL_REQUIRED", "This endpoint requires a principal and none was resolved.")
		}
		input, err := e.policyFor(r.Context(), principal)
		if err != nil {
			return ResolvedPolicy{}, err
		}
		policy, err = bindPolicy(e.repository, input.Policy, false)
		if err != nil {
			return ResolvedPolicy{}, invalidPolicy(err)
		}
		digest = input.Digest
	}
	constraints, _ := r.Context().Value(constraintsKey{}).([]Constraint)
	for _, constraint := range constraints {
		if constraint.Target != e.target {
			return ResolvedPolicy{}, routeError(403, "AUTHORIZATION_TARGET_MISMATCH", "Repository authorization target mismatch.")
		}
		patch, err := bindPolicy(e.repository, constraint.Policy, true)
		if err != nil {
			return ResolvedPolicy{}, invalidPolicy(err)
		}
		policy = Policy{narrowRead(policy.Read, patch.Read), narrowWrite(policy.Create, patch.Create), narrowWrite(policy.Update, patch.Update), narrowWrite(policy.Delete, patch.Delete)}
		digest = ""
	}
	return ResolvedPolicy{Policy: policy, Digest: digest}, nil
}

func invalidPolicy(err error) error {
	return apierror.New(apierror.Options{Status: apierror.Internal, Reason: "INTERNAL_ERROR", Domain: apierror.AppDomain, Message: "Internal server error.", Cause: err})
}

func nilPrincipal(principal any) bool {
	value := reflect.ValueOf(principal)
	switch value.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

func (e endpoint) handle(w http.ResponseWriter, r *http.Request) error {
	tooLarge := func() error { return routeError(413, "BODY_TOO_LARGE", "Repository request exceeds 1 MiB.") }
	if r.ContentLength > bodyLimit {
		return tooLarge()
	}
	requestBody := r.Body
	if requestBody == nil {
		requestBody = http.NoBody
	}
	body, err := io.ReadAll(io.LimitReader(requestBody, bodyLimit+1))
	if len(body) > bodyLimit {
		return tooLarge()
	}
	if err != nil {
		return routeError(400, "INVALID_JSON", "Request body must contain valid JSON.")
	}
	policy, err := e.resolvePolicy(r)
	if err != nil {
		return err
	}
	action := e.target.Action
	input, err := repoinput.Decode(action, r.Header.Get("Content-Type"), bytes.NewReader(body), e.maxLimit)
	if err != nil {
		return err
	}
	if isWrite(action) {
		return e.write(w, r, policy, input)
	}
	req, _, err := applyPolicy(e.repository, policy.Policy, action, input)
	if err != nil {
		return err
	}
	if action == repoinput.FindMany && acceptsStream(r.Header.Values("Accept")) {
		return e.stream(w, r, req)
	}
	data, err := e.repository.Execute(r.Context(), req)
	if err != nil {
		return err
	}
	if e.file != nil && (action == repoinput.FindOne || action == repoinput.FindMany) {
		if err := e.file.decorate(data); err != nil {
			return err
		}
	}
	return writeJSON(w, data)
}

func isWrite(action repoinput.Action) bool {
	return action == repoinput.CreateOne || action == repoinput.UpdateOne || action == repoinput.DeleteOne
}

func routeError(status int, reason, message string) error {
	return apierror.New(apierror.Options{Status: apierror.StatusFromHTTP(status), Reason: reason, Domain: apierror.AppDomain, HTTPStatus: status, Message: message})
}

func writeJSON(w http.ResponseWriter, data any) error {
	encoded, err := json.Marshal(struct {
		Data any `json:"data"`
	}{data})
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	_, _ = w.Write(encoded)
	return nil
}

func acceptsStream(headers []string) bool {
	for _, header := range headers {
		for _, value := range strings.Split(header, ",") {
			media, _, _ := strings.Cut(value, ";")
			if strings.EqualFold(strings.TrimSpace(media), streamMediaType) {
				return true
			}
		}
	}
	return false
}

func (e endpoint) stream(w http.ResponseWriter, r *http.Request, req repoinput.Request) error {
	started := false
	start := func() {
		started = true
		header := w.Header()
		header.Set("Content-Type", streamMediaType+"; charset=utf-8")
		header.Set("Cache-Control", "no-store")
		header.Set("X-Content-Type-Options", "nosniff")
		header.Add("Vary", "Accept")
	}
	controller := http.NewResponseController(w)
	writeFailed := false
	err := e.repository.Stream(r.Context(), req, func(row object) error {
		if e.file != nil {
			if err := e.file.decorateRecord(row); err != nil {
				return err
			}
		}
		frame, err := json.Marshal(struct {
			Type string `json:"type"`
			Data object `json:"data"`
		}{"record", row})
		if err != nil {
			return err
		}
		if !started {
			start()
		}
		if _, err := w.Write(append(frame, '\n')); err != nil {
			writeFailed = true
			return err
		}
		if err := controller.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
			writeFailed = true
			return err
		}
		return nil
	})
	if r.Context().Err() != nil || writeFailed {
		return nil
	}
	if err != nil {
		if !started {
			return err
		}
		payload := apierror.ToError(err).Payload("")
		frame := struct {
			Type  string           `json:"type"`
			Error apierror.Payload `json:"error"`
		}{"error", payload}
		encoded, encodeErr := json.Marshal(frame)
		if encodeErr != nil {
			frame.Error = apierror.ToError(encodeErr).Payload("")
			encoded, _ = json.Marshal(frame)
		}
		_, _ = w.Write(append(encoded, '\n'))
		return nil
	}
	if !started {
		start()
	}
	_, _ = io.WriteString(w, "{\"type\":\"end\"}\n")
	return nil
}
