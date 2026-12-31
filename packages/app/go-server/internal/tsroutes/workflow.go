package tsroutes

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

func (s *serviceRuntime) workflowCall(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
	scope, _ := ctx.Value(scopeKey{}).(*transactionScope)
	if scope == nil {
		return nil, errors.New("workflow requires an invocation")
	}
	switch method {
	case "workflow.digest":
		var in struct {
			Key  *string
			Data string
		}
		if err := json.Unmarshal(payload, &in); err != nil {
			return nil, err
		}
		digest := sha256.New()
		if in.Key != nil {
			digest = hmac.New(sha256.New, []byte(*in.Key))
		}
		digest.Write([]byte(in.Data))
		return json.Marshal(hex.EncodeToString(digest.Sum(nil)))
	case "workflow.equal":
		var in struct{ A, B []byte }
		if err := json.Unmarshal(payload, &in); err != nil {
			return nil, err
		}
		return json.Marshal(hmac.Equal(in.A, in.B))
	case "workflow.utf8":
		var in struct{ Text string }
		if err := json.Unmarshal(payload, &in); err != nil {
			return nil, err
		}
		return json.Marshal([]byte(in.Text))
	case "workflow.delay":
		var in struct{ Milliseconds int }
		if json.Unmarshal(payload, &in) != nil || in.Milliseconds < 0 || in.Milliseconds > 500 {
			return nil, errors.New("unsupported transaction retry delay")
		}
		timer := time.NewTimer(time.Duration(in.Milliseconds) * time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return json.RawMessage(`null`), nil
		}
	}
	return scope.transactions.Call(ctx, s.options.Query, method, payload)
}
