package apphost

import (
	"context"
	"time"
)

type operationKey struct{ scope, id string }
type deploymentWork struct {
	app      string
	digest   string
	queuedAt time.Time
	state    string
	cancel   context.CancelFunc
	done     chan struct{}
	status   Status
	err      error
}

type DeploymentProgress struct {
	State       string `json:"state"`
	QueueAhead  *int   `json:"queueAhead"`
	Cancellable bool   `json:"cancellable"`
}

func (h *Host) registerDeployment(ctx context.Context, key operationKey, spec Deployment) (context.Context, *deploymentWork, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if work := h.operations[key]; work != nil {
		return ctx, work, true
	}
	ctx, cancel := context.WithCancel(ctx)
	work := &deploymentWork{app: spec.AppID, digest: deploymentDigest(spec), queuedAt: time.Now(), state: "queued", cancel: cancel, done: make(chan struct{})}
	h.operations[key] = work
	return ctx, work, false
}

func (h *Host) finishDeployment(key operationKey, work *deploymentWork, status Status, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	work.cancel()
	work.status, work.err = status, err
	close(work.done)
	delete(h.operations, key)
}

func (h *Host) markRunning(key operationKey) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if work := h.operations[key]; work != nil && work.state == "queued" {
		work.state = "running"
	}
}

func (h *Host) deploymentProgress(key operationKey, id string) *DeploymentProgress {
	h.mu.Lock()
	defer h.mu.Unlock()
	work := h.operations[key]
	if work == nil || work.app != id {
		return nil
	}
	result := &DeploymentProgress{State: work.state, Cancellable: work.state != "cancelling"}
	if work.state == "queued" {
		ahead := 0
		for _, other := range h.operations {
			if other != work && other.state != "cancelling" && other.queuedAt.Before(work.queuedAt) {
				ahead++
			}
		}
		result.QueueAhead = &ahead
	}
	return result
}

func (h *Host) cancelDeployment(key operationKey, id string, queuedOnly bool) string {
	h.mu.Lock()
	work := h.operations[key]
	if work != nil && work.app == id {
		if work.state == "cancelling" {
			h.mu.Unlock()
			return "cancelling"
		}
		queued := work.state == "queued"
		if !queued && queuedOnly {
			h.mu.Unlock()
			return "tooLate"
		}
		work.state = "cancelling"
		work.cancel()
		h.mu.Unlock()
		if queued {
			return "cancelled"
		}
		return "cancelling"
	}
	h.mu.Unlock()
	if op, err := h.readOperation(key.scope, key.id); err == nil && op.AppID == id {
		return "tooLate"
	}
	return "notFound"
}
