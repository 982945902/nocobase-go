package tsroutes

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"time"

	"nocobase.local/server/internal/approvals/functions"
	"nocobase.local/server/internal/script"
)

type approvalCallKey struct{}
type approvalCall struct {
	functions.Call
	Ticket string `json:"ticket"`
}

func (call approvalCall) host(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
	if method == "jobs.active" && call.Ticket != "" {
		return json.Marshal(call.Ticket)
	}
	if method != "approval.repository" || call.Repository == nil {
		return nil, errors.New("unavailable approval function capability")
	}
	var query struct {
		Ticket, Collection, Operation string
		Options                       map[string]any
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	if len(payload) > 256<<10 || decoder.Decode(&query) != nil || query.Options == nil || query.Ticket != call.Ticket {
		return nil, errors.New("invalid approval function query")
	}
	value, err := call.Repository(ctx, query.Collection, query.Operation, query.Options)
	if err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

func (s *serviceRuntime) invokeApproval(ctx context.Context, call functions.Call) (functions.Result, error) {
	if !s.ready.Load() {
		return functions.Result{}, errors.New("approval function provider unavailable")
	}
	instance, err := s.acquire(ctx)
	if err != nil {
		return functions.Result{}, err
	}
	ctx, cancel := instance.requestContext(ctx)
	defer cancel()
	data, err := runApproval(ctx, instance, approvalCall{Call: call, Ticket: rand.Text()})
	if err != nil {
		return functions.Result{}, err
	}
	var answer struct {
		functions.Result
		Pending int
	}
	if err := json.Unmarshal(data, &answer); err != nil {
		return functions.Result{}, err
	}
	if answer.Pending != 0 {
		finish := func(ctx context.Context, committed bool) error {
			ctx, cancel := instance.requestContext(ctx)
			defer cancel()
			payload, err := json.Marshal(map[string]any{"approval": map[string]any{"finish": answer.Pending, "committed": committed}})
			if err != nil {
				return err
			}
			_, err = invokeService(context.WithValue(ctx, approvalCallKey{}, approvalCall{}), instance, payload)
			return err
		}
		if call.OnFinish == nil {
			_ = finish(ctx, false)
			return functions.Result{}, errors.New("approval function needs a transaction")
		}
		call.OnFinish(finish)
	}
	return answer.Result, nil
}

// The transaction stays with the caller while a promise waits. Resume only
// this invocation on its original VM, under the same absolute deadline.
func runApproval(ctx context.Context, instance *providerGeneration, call approvalCall) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, approvalCallKey{}, call)
	input, err := json.Marshal(map[string]any{"approval": call})
	if err != nil {
		return nil, err
	}
	var resume []byte
	for {
		data, err := invokeService(ctx, instance, input)
		if err != nil {
			if ctx.Err() == nil || errors.Is(err, script.ErrPoisoned) || errors.Is(err, script.ErrClosed) {
				return nil, err
			}
			break
		}
		var state struct {
			Waiting bool
			Next    *int64
			Answer  json.RawMessage
		}
		if err := json.Unmarshal(data, &state); err != nil {
			return nil, err
		}
		if !state.Waiting {
			return state.Answer, ctx.Err()
		}
		if state.Next == nil {
			<-ctx.Done()
			break
		}
		timer := time.NewTimer(time.Until(time.UnixMilli(*state.Next)))
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
		if ctx.Err() != nil {
			break
		}
		if resume == nil {
			resume, _ = json.Marshal(map[string]any{"approval": map[string]any{"ticket": call.Ticket, "resume": true}})
		}
		input = resume
	}
	cleanup, stop := context.WithTimeout(context.WithValue(context.WithoutCancel(ctx), approvalCallKey{}, approvalCall{}), time.Second)
	defer stop()
	abort, _ := json.Marshal(map[string]any{"approval": map[string]any{"ticket": call.Ticket, "abort": true, "timeout": errors.Is(ctx.Err(), context.DeadlineExceeded)}})
	_, err = invokeService(cleanup, instance, abort)
	return nil, errors.Join(ctx.Err(), err)
}
