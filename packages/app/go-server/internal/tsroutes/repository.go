package tsroutes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/repoinput"
	"nocobase.local/server/internal/reporouter"
	"nocobase.local/server/internal/tsrepository"
)

type repositoryRoute struct {
	Name, Collection, Connection string
	Action           repoinput.Action
	Options          reporouter.ActionOptions
	Policy           json.RawMessage
	Check            authorization.Check
	handler          http.Handler
}

func (r *repositoryRoute) operation() string {
	switch r.Action {
	case repoinput.FindOne, repoinput.FindMany, repoinput.Count, repoinput.Exists, repoinput.Aggregate, repoinput.GroupBy:
		return "read"
	case repoinput.CreateOne:
		return "create"
	case repoinput.UpdateOne:
		return "update"
	case repoinput.DeleteOne:
		return "delete"
	}
	return ""
}

func (r *repositoryRoute) bind(o Options) error {
	b := o.Authorization
	if b.Catalog == nil || !slices.Contains(b.Collections, r.Collection) || !slices.Contains(b.Resources, r.Check.Resource.ID) || r.Check.Resource.Type != "resource" || r.operation() == "" {
		return errors.New("repository exposure was not granted")
	}
	target, ok := b.Catalog.Lookup(r.Collection)
	if !ok {
		return errors.New("missing authorized collection")
	}
	policy, err := tsrepository.ParsePolicy(r.Policy)
	if err != nil {
		return err
	}
	exposure := reporouter.Exposure{Name: r.Name, Collection: r.Collection, Actions: map[repoinput.Action]reporouter.ActionOptions{r.Action: r.Options}, Policy: &policy}
	return reporouter.Register(http.NewServeMux(), reporouter.Options{
		Exposures: []reporouter.Exposure{exposure},
		Resolve:   func(string, string) (*collection.Collection, error) { return target, nil },
		Idempotency: &reporouter.Idempotency{Required: true, Principal: func(request *http.Request) (string, error) {
			user, err := o.authenticate(request)
			if err != nil {
				return "", err
			}
			return o.AppName + ":" + user, nil
		}},
		Wrap: func(_ reporouter.Target, h http.Handler) http.Handler { r.handler = h; return h },
	})
}

func (f *permissionFrame) constrained(ctx context.Context) context.Context {
	return reporouter.WithConstraint(ctx, *f.constraint)
}
func (f *permissionFrame) bind(check authorization.Check, scope actionScope, policy map[string]any) (json.RawMessage, error) {
	r := f.route
	if r == nil || r.Check != check || r.Collection != scope.collection || r.operation() != scope.On || f.constraint != nil {
		return nil, errors.New("invalid repository authorization target")
	}
	raw, err := json.Marshal(policy)
	if err != nil {
		return nil, err
	}
	parsed, err := tsrepository.ParsePolicy(raw)
	if err != nil {
		return nil, err
	}
	f.constraint = &reporouter.Constraint{Target: reporouter.Target{Repository: r.Name, Collection: r.Collection, Action: r.Action}, Policy: parsed}
	return allowed(true)
}
