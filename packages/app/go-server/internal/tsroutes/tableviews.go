package tsroutes

import (
	"context"
	"encoding/json"
	"errors"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/tableviews"
)

type tableReaderKey struct{}

func (s *serviceRuntime) registerTableSources(spec manifest) error {
	if s.options.TableViewSources == nil {
		return errors.New("table views are not enabled")
	}
	if spec.TablePermissions {
		if s.options.TableViewACL == nil {
			return errors.New("table view permissions require authorization")
		}
		var err error
		if place := spec.TablePlacement; place != nil {
			err = tableviews.RegisterTableViewPermissionsIn(s.options.TableViewACL, place.Section, place.Subsection, authorization.Label(place.Title))
		} else {
			err = tableviews.RegisterTableViewPermissions(s.options.TableViewACL)
		}
		if err != nil {
			return err
		}
	}
	for _, source := range spec.TableSources {
		key := source.Key
		release, err := s.options.TableViewSources.Register(source, tableviews.Access{
			CanRead: func(ctx context.Context, reader tableviews.Reader) error {
				_, err := s.tableAccess(ctx, reader, key, "canRead")
				return err
			},
			CanCustomize: func(ctx context.Context, reader tableviews.Reader) (bool, error) {
				return s.tableAccess(ctx, reader, key, "canCustomize")
			},
			CanPublish: func(ctx context.Context, reader tableviews.Reader) (bool, error) {
				return s.tableAccess(ctx, reader, key, "canPublish")
			},
		})
		if err != nil {
			return err
		}
		s.releases = append(s.releases, release)
	}
	return nil
}

func (s *serviceRuntime) tableAccess(ctx context.Context, reader tableviews.Reader, key, method string) (bool, error) {
	if !s.ready.Load() || reader.Permissions == nil || reader.UserID != reader.Permissions.Principal().ID {
		return false, errors.New("table view access unavailable")
	}
	input, err := json.Marshal(map[string]any{"tableAccess": map[string]string{"key": key, "method": method, "userId": reader.UserID}})
	if err != nil {
		return false, err
	}
	instance, err := s.acquire(ctx)
	if err != nil {
		return false, err
	}
	ctx, cancel := instance.requestContext(ctx)
	defer cancel()
	data, err := invokeService(context.WithValue(ctx, tableReaderKey{}, reader), instance, input)
	if err != nil {
		return false, err
	}
	var result struct {
		Allowed *bool
		Problem *apierror.Options
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return false, err
	}
	if result.Problem != nil {
		return false, apierror.New(*result.Problem)
	}
	if result.Allowed == nil || method == "canRead" && !*result.Allowed {
		return false, errors.New("invalid table view access decision")
	}
	return *result.Allowed, nil
}

func tablePermission(ctx context.Context, reader tableviews.Reader, method string, payload json.RawMessage) (json.RawMessage, error) {
	p := reader.Permissions
	switch method {
	case "authorization.identity":
		subjects, err := p.Subjects()
		if err != nil {
			return nil, err
		}
		return allowed(map[string]any{"principal": p.Principal(), "subjects": subjects})
	case "authorization.snapshot":
		snapshot, err := p.Snapshot(ctx)
		if err != nil {
			return nil, err
		}
		return allowed(snapshot)
	case "authorization.can", "authorization.require":
		var check authorization.Check
		if err := json.Unmarshal(payload, &check); err != nil {
			return nil, err
		}
		if method == "authorization.can" {
			return allowed(p.Can(ctx, check))
		}
		return requireAction(ctx, p, check)
	default:
		return nil, errors.New("unsupported table view access operation")
	}
}
