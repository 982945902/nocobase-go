package tsroutes

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"

	"nocobase.local/server/internal/script"
)

var nextReadID atomic.Uint64

type deferredRead func(context.Context) (map[string]any, error)

func (run deferredRead) invoke(ctx context.Context, id string, invoke invokeScript, payload json.RawMessage) (out json.RawMessage, err error) {
	defer func() {
		if err != nil && !errors.Is(err, script.ErrPoisoned) && !errors.Is(err, script.ErrClosed) {
			cancel, _ := json.Marshal(map[string]any{"readResume": map[string]any{"id": id, "cancel": true}})
			_, cleanup := invoke(context.WithoutCancel(ctx), cancel)
			err = errors.Join(err, cleanup)
		}
	}()
	out, err = invoke(ctx, payload)
	if err != nil {
		return nil, err
	}
	var pending struct{ ReadID string }
	if err = json.Unmarshal(out, &pending); err != nil || pending.ReadID == "" {
		return out, err
	}
	if pending.ReadID != id {
		return nil, errors.New("invalid deferred read continuation")
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	result, err := run(ctx)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	resume, err := json.Marshal(map[string]any{"readResume": map[string]any{"id": id, "value": result}})
	if err != nil {
		return nil, err
	}
	return invoke(ctx, resume)
}
