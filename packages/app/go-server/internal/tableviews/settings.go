package tableviews

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/sqlsyntax"
	"nocobase.local/server/internal/submission"
	"nocobase.local/server/internal/tsquery"
)

// Binding binds only the stock table-settings provider to the application's source registry.
type Binding struct {
	db          *sql.DB
	app         string
	sources     *Registry
	repository  *tsquery.Adapter
	permissions func(*http.Request) (*authorization.Permissions, error)
}

func NewBinding(db *sql.DB, app string, sources *Registry, catalog *collection.Catalog, permissions func(*http.Request) (*authorization.Permissions, error)) *Binding {
	fields := []string{"id", "tableKey", "scope", "ownerId", "name", "audience", "config", "sort", "isDefault", "createdAt", "updatedAt"}
	repo := tsquery.New(db, sqlsyntax.PostgreSQL, catalog, tsquery.Grants{"tableViews": {
		Select: fields, Insert: fields, Update: []string{"tableKey", "scope", "ownerId", "config", "updatedAt"}, Delete: []string{"tableKey", "scope", "ownerId"},
	}})
	return &Binding{db: db, app: app, sources: sources, repository: repo, permissions: permissions}
}

type SettingsRequest struct {
	*Binding
	request     *http.Request
	reader      Reader
	source      *registeredSource
	read, write bool
	tx          *sql.Tx
	receipt     string
	result      json.RawMessage
	failure     error
}

func (s *Binding) Open(r *http.Request) (*SettingsRequest, error) {
	p, err := s.permissions(r)
	if err != nil {
		return nil, err
	}
	return &SettingsRequest{Binding: s, request: r, reader: Reader{UserID: p.Principal().ID, Permissions: p}}, nil
}

func (v *SettingsRequest) Reader() Reader { return v.reader }
func (v *SettingsRequest) Close() {
	if v.tx != nil {
		v.tx.Rollback()
	}
}
func (v *SettingsRequest) Finish(ctx context.Context, output json.RawMessage) error {
	if v.failure != nil {
		return v.failure
	}
	if v.tx == nil {
		return nil
	}
	var out struct{ Response *struct{ Status int } }
	if err := json.Unmarshal(output, &out); err != nil {
		return err
	}
	if out.Response == nil || out.Response.Status != http.StatusOK {
		return nil
	}
	if v.result == nil {
		return errors.New("missing table settings receipt result")
	}
	if err := submission.Complete(ctx, v.tx, v.receipt, v.result); err != nil {
		return err
	}
	v.tx = nil
	return nil
}

func (v *SettingsRequest) Call(ctx context.Context, method string, data json.RawMessage) (json.RawMessage, error) {
	if v.failure != nil {
		return nil, v.failure
	}
	result, err := v.dispatch(ctx, method, data)
	if err != nil {
		v.failure = err
		return nil, errors.New("table settings operation failed")
	}
	return json.Marshal(result)
}

func (v *SettingsRequest) dispatch(ctx context.Context, method string, data json.RawMessage) (any, error) {
	if method == "tableSettings.source" {
		var req struct{ Key string }
		if err := json.Unmarshal(data, &req); err != nil {
			return nil, err
		}
		if v.source != nil {
			return nil, errors.New("table already selected")
		}
		v.source = v.sources.get(req.Key)
		if v.source == nil {
			return nil, nil
		}
		return v.source.source, nil
	}
	if v.source == nil {
		return nil, errors.New("table source required")
	}
	if method == "tableSettings.canRead" {
		err := v.source.access.CanRead(ctx, v.reader)
		v.read = err == nil
		return v.read, err
	}
	if !v.read {
		return nil, errors.New("table access required")
	}
	shared := strings.HasSuffix(strings.TrimRight(v.request.URL.Path, "/"), "/tableViewDefaults")
	switch method {
	case "tableSettings.canCustomize", "tableSettings.canPublish":
		publish := method == "tableSettings.canPublish"
		check := v.source.access.CanCustomize
		if publish {
			check = v.source.access.CanPublish
		}
		ok, err := check(ctx, v.reader)
		if shared == publish {
			v.write = ok && err == nil
		}
		return ok, err
	case "tableSettings.begin":
		if !v.write || v.tx != nil || v.request.Method != http.MethodPut && v.request.Method != http.MethodDelete {
			return nil, errors.New("table settings write not permitted")
		}
		var req struct {
			Operation string
			Input     json.RawMessage
		}
		if err := json.Unmarshal(data, &req); err != nil {
			return nil, err
		}
		key := strings.Join(v.request.Header.Values("Idempotency-Key"), ", ")
		if key == "" {
			return nil, apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Reason: "INVALID_OPERATION_KEY", Domain: apierror.AppDomain, Message: "An operation key must contain a millisecond timestamp and UUID."})
		}
		tx, id, prior, err := submission.Begin(v.request.Context(), v.db, key, v.app+":"+v.reader.UserID, req.Operation, req.Input)
		if err != nil {
			return nil, err
		}
		if tx == nil {
			p, err := v.permissions(v.request)
			if err != nil {
				return nil, err
			}
			if p.Principal() != v.reader.Permissions.Principal() {
				return nil, viewError(apierror.PermissionDenied, "AUTHORIZATION_DENIED", "Authorization denied")
			}
			v.reader.Permissions = p
			v.read = false
			v.write = false
			return map[string]any{"replayed": true, "data": prior}, nil
		}
		v.tx, v.receipt = tx, id
		return map[string]bool{"replayed": false}, nil
	case "tableSettings.result":
		if v.tx == nil || v.result != nil {
			return nil, errors.New("unexpected table settings result")
		}
		var reply struct{ Result json.RawMessage }
		if err := json.Unmarshal(data, &reply); err != nil {
			return nil, err
		}
		v.result = reply.Result
		return nil, nil
	case "tsquery.repository":
		var req struct {
			Transaction *string
			Input       struct {
				Table, Operation string
				Filter           map[string]string
				Update           map[string]json.RawMessage
			}
		}
		if err := json.Unmarshal(data, &req); err != nil {
			return nil, err
		}
		q := req.Input
		f := q.Filter
		if q.Table != "tableViews" || len(f) != 3 || f["tableKey"] != v.source.source.Key || v.result != nil {
			return nil, errors.New("invalid table settings query")
		}
		personal := f["scope"] == "personal" && f["ownerId"] == v.reader.UserID
		everyone := f["scope"] == "default" && f["ownerId"] == Everyone
		if !personal && !everyone {
			return nil, errors.New("invalid table settings owner")
		}
		if v.tx == nil {
			if req.Transaction != nil || v.request.Method != http.MethodGet || q.Operation != "findOne" {
				return nil, errors.New("table settings transaction required")
			}
		} else {
			if req.Transaction == nil || *req.Transaction != "" || shared != everyone || !v.write {
				return nil, errors.New("invalid table settings transaction")
			}
			if v.request.Method == http.MethodPut && q.Operation != "upsertOne" || v.request.Method == http.MethodDelete && q.Operation != "findOne" && q.Operation != "deleteMany" {
				return nil, errors.New("invalid table settings mutation")
			}
			for key := range q.Update {
				if key != "updatedAt" && key != "config" {
					return nil, errors.New("immutable table settings key")
				}
			}
		}
		transactions := tsquery.Transactions{Borrowed: v.tx}
		return transactions.Call(ctx, v.repository, method, data)
	}
	return nil, errors.New("unsupported table settings capability")
}
