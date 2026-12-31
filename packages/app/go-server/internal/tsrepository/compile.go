// Package tsrepository projects packaged TypeScript repository declarations
// into the native Go repository router.
package tsrepository

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"reflect"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/repoinput"
	"nocobase.local/server/internal/reporouter"
	"nocobase.local/server/internal/script"
	"nocobase.local/server/internal/submission"
)

type declaration struct {
	Name, Collection, Connection string
	Actions                      map[repoinput.Action]reporouter.ActionOptions
	File                         *reporouter.FileExposure
	Policy                       *reporouter.Policy
	NormalizedPolicy             json.RawMessage
	DynamicPolicy                bool
}

func completePolicy(policy *reporouter.Policy) bool {
	return policy != nil && policy.Read != nil && policy.Create != nil && policy.Update != nil && policy.Delete != nil
}

type pluginManifest struct {
	Owner       string
	HasDatabase bool
	Exposures   []declaration
	Error       string
}

// Compile evaluates a bundle produced by Package or PackagePlugin. Principal authenticates
// requests. For a dynamic policy, its JSON object becomes the TypeScript context's auth value.
func Compile(ctx context.Context, compiler script.Compiler, entry string, options reporouter.Options) (reporouter.Options, error) {
	if options.Principal == nil {
		return reporouter.Options{}, fmt.Errorf("compiled repository routes require a principal resolver")
	}
	if compiler == nil {
		return reporouter.Options{}, fmt.Errorf("compiled repository routes require a script compiler")
	}
	source, err := os.ReadFile(entry)
	if err != nil {
		return reporouter.Options{}, err
	}
	program, err := compileDeclarations(compiler, entry, string(source))
	if err != nil {
		return reporouter.Options{}, err
	}
	manifest, err := readDeclarations(ctx, program)
	if err != nil {
		return reporouter.Options{}, err
	}
	dynamic := make(map[string]bool, len(manifest.Exposures))
	exposures := make([]reporouter.Exposure, 0, len(options.Exposures)+len(manifest.Exposures))
	exposures = append(exposures, options.Exposures...)
	for _, entry := range manifest.Exposures {
		exposure := reporouter.Exposure{
			Name: entry.Name, Collection: entry.Collection, Connection: entry.Connection,
			Actions: entry.Actions, File: entry.File, Policy: entry.Policy,
		}
		if entry.DynamicPolicy {
			exposure.PolicyFor = func(ctx context.Context, principal any) (reporouter.ResolvedPolicy, error) {
				return resolvePolicy(ctx, program, entry.Name, principal)
			}
		} else if len(entry.NormalizedPolicy) != 0 {
			exposure.StaticPolicyDigest, err = submission.Digest(entry.NormalizedPolicy)
			if err != nil {
				return reporouter.Options{}, fmt.Errorf("digesting repository policy for %q: %w", entry.Name, err)
			}
		}
		dynamic[entry.Name] = entry.DynamicPolicy
		exposures = append(exposures, exposure)
	}
	wrap, principal := options.Wrap, options.Principal
	options.Exposures = exposures
	options.Principal = func(r *http.Request) (any, error) {
		if value := r.Context().Value(resolvedPrincipal{}); value != nil {
			return value, nil
		}
		return principal(r)
	}
	options.Wrap = func(target reporouter.Target, next http.Handler) http.Handler {
		if cache, owned := dynamic[target.Repository]; owned {
			next = authenticated(principal, cache, next)
		}
		if wrap != nil {
			next = wrap(target, next)
		}
		return next
	}
	return options, nil
}

func compileDeclarations(compiler script.Compiler, entry, source string) (script.Program, error) {
	program, err := compiler.Compile(entry, source, "repositoryExposures")
	if err != nil {
		return nil, fmt.Errorf("compiling repository declarations: %w", err)
	}
	return program, nil
}

func readDeclarations(ctx context.Context, program script.Program) (pluginManifest, error) {
	result, err := program.Call(ctx, json.RawMessage(`null`))
	if err != nil {
		return pluginManifest{}, fmt.Errorf("evaluating repository declarations: %w", err)
	}
	var manifest pluginManifest
	if err := decode(result, &manifest); err != nil {
		return pluginManifest{}, fmt.Errorf("decoding repository declarations: %w", err)
	}
	if manifest.Error != "" {
		return pluginManifest{}, fmt.Errorf("evaluating repository declarations: %s", manifest.Error)
	}
	if len(manifest.Exposures) == 0 {
		return pluginManifest{}, fmt.Errorf("no repository API exposures were declared")
	}
	seen := make(map[string]bool, len(manifest.Exposures))
	for _, entry := range manifest.Exposures {
		if seen[entry.Name] {
			return pluginManifest{}, fmt.Errorf("repository API exposure %q is declared more than once", entry.Name)
		}
		if entry.DynamicPolicy {
			if entry.Policy != nil || len(entry.NormalizedPolicy) != 0 {
				return pluginManifest{}, fmt.Errorf("repository API exposure %q declares both static and dynamic policies", entry.Name)
			}
		} else if !completePolicy(entry.Policy) {
			return pluginManifest{}, fmt.Errorf("repository API exposure %q has an incomplete policy", entry.Name)
		}
		seen[entry.Name] = true
	}
	return manifest, nil
}

func decode(result json.RawMessage, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(result))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	return decoder.Decode(target)
}

func resolvePolicy(ctx context.Context, program script.Program, name string, principal any) (reporouter.ResolvedPolicy, error) {
	policy, err := evaluatePolicy(ctx, program, name, principal)
	if err != nil {
		return reporouter.ResolvedPolicy{}, apierror.New(apierror.Options{
			Status: apierror.Internal, Reason: "INVALID_POLICY", Domain: apierror.AppDomain,
			Message: "The repository policy could not be evaluated.", Cause: err,
		})
	}
	if policy.Policy.Read == nil {
		return reporouter.ResolvedPolicy{}, apierror.New(apierror.Options{
			Status: apierror.PermissionDenied, Reason: "PRINCIPAL_REQUIRED", Domain: apierror.AppDomain,
			Message: "This endpoint requires a principal and none was resolved.",
		})
	}
	return policy, nil
}

func evaluatePolicy(ctx context.Context, program script.Program, name string, principal any) (reporouter.ResolvedPolicy, error) {
	input, err := json.Marshal(struct {
		Repository string `json:"repository"`
		Auth       any    `json:"auth"`
	}{name, principal})
	if err != nil {
		return reporouter.ResolvedPolicy{}, err
	}
	result, err := program.Call(ctx, input)
	if err != nil {
		return reporouter.ResolvedPolicy{}, err
	}
	var resolved struct {
		Policy           *reporouter.Policy
		NormalizedPolicy json.RawMessage
		MissingPrincipal bool
		Error            string
	}
	if err := decode(result, &resolved); err != nil {
		return reporouter.ResolvedPolicy{}, err
	}
	if resolved.Error != "" {
		return reporouter.ResolvedPolicy{}, fmt.Errorf("repository %q: %s", name, resolved.Error)
	}
	if resolved.MissingPrincipal && resolved.Policy == nil && len(resolved.NormalizedPolicy) == 0 {
		return reporouter.ResolvedPolicy{}, nil
	}
	if !completePolicy(resolved.Policy) || len(resolved.NormalizedPolicy) == 0 || resolved.MissingPrincipal {
		return reporouter.ResolvedPolicy{}, fmt.Errorf("repository %q returned an incomplete policy", name)
	}
	digest, err := submission.Digest(resolved.NormalizedPolicy)
	if err != nil {
		return reporouter.ResolvedPolicy{}, err
	}
	return reporouter.ResolvedPolicy{Policy: *resolved.Policy, Digest: digest}, nil
}

type resolvedPrincipal struct{}

func authenticated(resolve func(*http.Request) (any, error), cache bool, next http.Handler) http.Handler {
	return apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		principal, err := resolve(r)
		if err != nil {
			return err
		}
		value := reflect.ValueOf(principal)
		missing := !value.IsValid()
		switch value.Kind() {
		case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
			missing = value.IsNil()
		}
		if missing {
			return apierror.New(apierror.Options{
				Status: apierror.Unauthenticated, Reason: "AUTHENTICATION_REQUIRED",
				Domain: "authentication", Message: "Authentication required.",
			})
		}
		if cache {
			r = r.WithContext(context.WithValue(r.Context(), resolvedPrincipal{}, principal))
		}
		next.ServeHTTP(w, r)
		return nil
	})
}
