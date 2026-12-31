package tsroutes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/explorer"
	"nocobase.local/server/internal/script"
)

var inspectionID atomic.Uint64

type inspectionKey struct{}
type inspectionRequest struct {
	connection, collection string
	pending                string
	read                   explorer.Read
}

func validateExplorer(spec manifest) error {
	const base = "/databaseExplorer/connections"
	const collections = base + "/:connection/collections"
	required := map[string]bool{base: true, collections: true, collections + "/:collection": true, collections + "/:collection/physicalSchema": true}
	for _, route := range spec.Routes {
		if !required[route.Path] || route.Scope != "api" || route.Method != http.MethodGet || !route.Auth || !route.Authz {
			return errors.New("invalid database explorer route")
		}
		delete(required, route.Path)
	}
	if len(required) != 0 {
		return errors.New("missing database explorer route")
	}
	return nil
}

func beginInspection(ctx context.Context, data json.RawMessage) (json.RawMessage, error) {
	request, _ := ctx.Value(inspectionKey{}).(*inspectionRequest)
	permissions, _ := ctx.Value(permissionsKey{}).(*authorization.Permissions)
	if request == nil || request.connection == "" || request.pending != "" || permissions == nil || !permissions.Can(ctx, authorization.ActionAccess("databaseExplorer", "read")) {
		return nil, errors.New("unauthorized inspection")
	}
	var input struct {
		Connection string
		Timeout    int
		explorer.Read
	}
	if err := json.Unmarshal(data, &input); err != nil || input.Connection != request.connection || input.Timeout != 30000 {
		return nil, errors.New("invalid inspection")
	}
	request.read = input.Read
	request.pending = fmt.Sprint(inspectionID.Add(1))
	return json.Marshal(request.pending)
}

func (r *inspectionRequest) discard(ctx context.Context, invoke invokeScript) error {
	data, _ := json.Marshal(map[string]any{"inspection": map[string]any{"id": r.pending, "cancel": true}})
	_, err := invoke(context.WithoutCancel(ctx), data)
	return err
}

// Database waits run outside the isolate. Only the originating generation can resume this read.
func (r *inspectionRequest) resume(ctx context.Context, b *explorer.Binding, invoke invokeScript) (out json.RawMessage, err error) {
	query, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var snapshot *explorer.Inspection
	defer func() {
		if snapshot != nil {
			snapshot.Close()
		}
		if r.pending != "" && !errors.Is(err, script.ErrPoisoned) && !errors.Is(err, script.ErrClosed) {
			err = errors.Join(err, r.discard(ctx, invoke))
		}
	}()
	for n := 0; r.pending != ""; n++ {
		if n >= 4 {
			return nil, errors.New("excess database explorer operations")
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var failure error
		if snapshot == nil {
			snapshot, failure = b.Open(query, r.connection, r.collection)
		}
		var value any
		if failure == nil {
			value, failure = snapshot.Read(query, r.read)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		response := map[string]any{"id": r.pending}
		var pg interface{ SQLState() string }
		switch {
		case query.Err() != nil:
			response["error"] = "timeout"
		case errors.As(failure, &pg) && pg.SQLState() == "42501":
			response["error"] = "42501"
		case failure != nil:
			response["error"] = "unreachable"
		default:
			response["value"] = value
		}
		input, err := json.Marshal(map[string]any{"inspection": response})
		if err != nil {
			return nil, err
		}
		id := r.pending
		r.pending = ""
		out, err = invoke(ctx, input)
		if err != nil {
			if r.pending == "" {
				r.pending = id
			}
			return nil, err
		}
	}
	return out, nil
}
