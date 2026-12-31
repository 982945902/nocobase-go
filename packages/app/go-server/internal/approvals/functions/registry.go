package functions

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

type View struct {
	Name       string         `json:"name"`
	Title      string         `json:"title"`
	ReadOnly   bool           `json:"readOnly"`
	Delivery   string         `json:"delivery"`
	Deprecated *bool          `json:"deprecated,omitempty"`
	TimeoutMS  int            `json:"timeoutMs,omitempty"`
	Args       map[string]any `json:"args"`
	Result     map[string]any `json:"result"`
}

type Call struct {
	Name           string                                                             `json:"name"`
	Async          bool                                                               `json:"async,omitempty"`
	ValidateOnly   bool                                                               `json:"validateOnly,omitempty"`
	Actor          map[string]any                                                     `json:"actor"`
	Before         bool                                                               `json:"before"`
	IdempotencyKey string                                                             `json:"idempotencyKey"`
	Args           any                                                                `json:"args"`
	Repository     func(context.Context, string, string, map[string]any) (any, error) `json:"-"`
	OnFinish       func(func(context.Context, bool) error)                            `json:"-"`
}

type Result struct {
	Value      any     `json:"value"`
	RefChanged bool    `json:"refChanged,omitempty"`
	Reference  *string `json:"reference"`
}

type Handler func(context.Context, Call) (Result, error)

type function struct {
	view   View
	invoke Handler
}

// Registration finishes during provider boot, before the first request.
type Registry struct {
	entries map[string]function
	ready   atomic.Bool
	recover func(context.Context) error
}

func (r *Registry) OnDeliveryReady(recoverPending func(context.Context) error) {
	r.recover = recoverPending
}

func (r *Registry) StartDelivery(ctx context.Context) error {
	r.ready.Store(true)
	if r.recover != nil {
		return r.recover(ctx)
	}
	return nil
}

func (r *Registry) DeliveryReady() bool { return r.ready.Load() }

func (r *Registry) Register(views []View, invoke Handler) error {
	if r == nil || invoke == nil {
		return errors.New("approval functions require the approvals plugin")
	}
	if r.entries == nil {
		r.entries = make(map[string]function, len(views))
	}
	for _, view := range views {
		if _, exists := r.entries[view.Name]; exists {
			return fmt.Errorf("approval function %q is already registered", view.Name)
		}
		r.entries[view.Name] = function{view, invoke}
	}
	return nil
}

func (r *Registry) List() []View {
	views := []View{}
	if r == nil {
		return views
	}
	for _, fn := range r.entries {
		views = append(views, fn.view)
	}
	slices.SortFunc(views, func(a, b View) int {
		if order := strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); order != 0 {
			return order
		}
		return cmp.Compare(b.Name, a.Name)
	})
	return views
}

func (r *Registry) Invoke(ctx context.Context, call Call) (Result, error) {
	fn, ok := r.entries[call.Name]
	if call.Async {
		if !ok || (fn.view.Delivery != "async" && fn.view.Delivery != "both") || call.Before {
			return Result{}, errors.New("the approval function cannot be queued")
		}
		call.Repository, call.OnFinish = nil, nil
	} else if !ok || fn.view.Delivery == "async" || call.ValidateOnly || call.Before && !fn.view.ReadOnly {
		return Result{}, errors.New("the approval function is not available to this hook")
	}
	if fn.view.TimeoutMS != 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(fn.view.TimeoutMS)*time.Millisecond)
		defer cancel()
	}
	return fn.invoke(ctx, call)
}
