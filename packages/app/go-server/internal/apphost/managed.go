package apphost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"time"
)

type AppStatus struct {
	Definition Definition `json:"definition"`
	App        *Snapshot  `json:"app"`
	Lifecycle  Lifecycle  `json:"lifecycle"`
}

type Lifecycle struct {
	State          string             `json:"state"`
	LastAccessedAt time.Time          `json:"lastAccessedAt"`
	LastFailure    *ActivationFailure `json:"lastFailure"`
}

type ActivationFailure struct {
	At    time.Time `json:"at"`
	Error string    `json:"error"`
}

type Snapshot struct {
	ID             string    `json:"id"`
	Name           string    `json:"appName"`
	BasePath       string    `json:"basePath"`
	Backend        string    `json:"backend"`
	ConfigVersion  string    `json:"configVersion"`
	DesiredVersion string    `json:"desiredVersion"`
	State          string    `json:"state"`
	ActiveRequests int       `json:"activeRequests"`
	LastAccessedAt time.Time `json:"lastAccessedAt"`
	Endpoint       struct {
		Kind string `json:"kind"`
	} `json:"endpoint"`
}

type DeploymentStatus struct {
	ID            string    `json:"id"`
	AppID         string    `json:"appId"`
	ScopeID       string    `json:"scopeId,omitempty"`
	OperationID   string    `json:"operationId,omitempty"`
	Version       string    `json:"version,omitempty"`
	Artifact      string    `json:"artifact,omitempty"`
	DesiredState  string    `json:"desiredState"`
	ObservedState string    `json:"observedState"`
	Revision      int64     `json:"revision"`
	CacheHit      *bool     `json:"cacheHit"`
	App           *Snapshot `json:"app"`
	Lifecycle     Lifecycle `json:"lifecycle"`
	Error         *string   `json:"error"`
}

type Status struct {
	HostID             string             `json:"hostId"`
	Mode               string             `json:"mode"`
	Runtime            HostRuntime        `json:"runtime"`
	Ready              bool               `json:"ready"`
	DesiredRevision    int64              `json:"desiredRevision"`
	ReconciledRevision int64              `json:"reconciledRevision"`
	Deployments        []DeploymentStatus `json:"deployments"`
	Scope              *ScopeRevision     `json:"scope,omitempty"`
}

type HostRuntime struct {
	Platform  string `json:"platform"`
	Arch      string `json:"arch"`
	GoVersion string `json:"goVersion"`
}

func hostRuntime() HostRuntime { return HostRuntime{runtime.GOOS, runtime.GOARCH, runtime.Version()} }

type ScopeRevision struct {
	ID       string `json:"id"`
	Revision int64  `json:"revision"`
}
type StatusQuery struct {
	Scope  string   `json:"scope,omitempty"`
	AppIDs []string `json:"appIds,omitempty"`
}

type ApplyResult struct {
	Accepted bool                  `json:"accepted"`
	Revision int64                 `json:"revision"`
	Status   Status                `json:"status"`
	Rejected *[]RejectedDeployment `json:"rejected,omitempty"`
}

type RejectedDeployment struct {
	Index        int    `json:"index"`
	AppID        string `json:"appId"`
	DeploymentID string `json:"deploymentId"`
	ErrorCode    string `json:"errorCode"`
	Error        string `json:"error"`
}

func (h *Host) Status(query StatusQuery) Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	status := Status{HostID: h.instance, Mode: h.cfg.Mode, Runtime: hostRuntime(), Ready: h.started && !h.closed, Deployments: []DeploymentStatus{}}
	if h.cfg.Mode == "managed" && len(h.revisions) == 0 && len(h.apps) == 0 {
		status.Ready = false
	}
	if state, ok := h.revisions[query.Scope]; ok && query.Scope != "" {
		status.Scope = &ScopeRevision{query.Scope, state.Revision}
		status.DesiredRevision = state.Revision
	}
	if query.Scope == "" {
		status.DesiredRevision = h.revisions[unscoped].Revision
	}
	status.ReconciledRevision = status.DesiredRevision
	ids := map[string]bool{}
	for _, id := range query.AppIDs {
		ids[id] = true
	}
	for id, s := range h.apps {
		scope := scopeID(s.spec.Scope)
		if query.Scope != "" && scope != query.Scope || len(ids) > 0 && !ids[id] {
			continue
		}
		app := slotStatus(s)
		observed := "stopped"
		if app.App != nil {
			observed = "running"
		} else if app.Lifecycle.State == "starting" {
			observed = "pending"
		}
		var failure *string
		if s.failure != nil {
			message := s.failure.Error()
			failure = &message
			observed = "failed"
			if s.runtime == nil {
				status.Ready = false
			}
		}
		if scope == unscoped {
			scope = ""
		}
		status.Deployments = append(status.Deployments, DeploymentStatus{ID: s.spec.ID, AppID: id, ScopeID: scope, OperationID: s.spec.OperationID, Version: s.def.Version, Artifact: s.spec.Artifact.Checksum, DesiredState: s.spec.DesiredState, ObservedState: observed, Revision: s.revision, CacheHit: s.cacheHit, App: app.App, Lifecycle: app.Lifecycle, Error: failure})
	}
	sort.Slice(status.Deployments, func(i, j int) bool { return status.Deployments[i].ID < status.Deployments[j].ID })
	return status
}

func (h *Host) appStatus(id string) AppStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s := h.apps[id]; s != nil {
		return slotStatus(s)
	}
	return AppStatus{}
}

func slotStatus(s *slot) AppStatus {
	result := AppStatus{Definition: s.def, Lifecycle: Lifecycle{State: "stopped", LastAccessedAt: s.last}}
	if s.failure != nil {
		result.Lifecycle.LastFailure = &ActivationFailure{s.failedAt, s.failure.Error()}
	}
	if s.start != nil {
		result.Lifecycle.State = "starting"
	} else if s.dormant {
		result.Lifecycle.State = "dormant"
	}
	if r := s.runtime; r != nil && r.healthy() {
		result.Lifecycle.State = "running"
		result.App = &Snapshot{ID: s.def.ID, Name: s.def.Name, BasePath: s.def.BasePath, Backend: s.def.Backend, ConfigVersion: s.def.ConfigCode, DesiredVersion: s.def.Version, State: "active", ActiveRequests: r.inFlight, LastAccessedAt: s.last}
		result.App.Endpoint.Kind = map[string]string{InProcess: "in-process", Process: "local-http", ExternalService: "external-http"}[s.def.Backend]
	}
	return result
}

func (h *Host) listing() ([]Definition, []Snapshot) {
	h.mu.Lock()
	defer h.mu.Unlock()
	definitions, active := []Definition{}, []Snapshot{}
	for _, s := range h.apps {
		definitions = append(definitions, s.def)
		if app := slotStatus(s).App; app != nil {
			active = append(active, *app)
		}
	}
	sort.Slice(definitions, func(i, j int) bool { return definitions[i].ID < definitions[j].ID })
	sort.Slice(active, func(i, j int) bool { return active[i].ID < active[j].ID })
	return definitions, active
}

func (h *Host) ApplySet(ctx context.Context, set DeploymentSet, restore bool) (ApplyResult, error) {
	if h.cfg.Mode != "managed" {
		return ApplyResult{}, fmt.Errorf("deployment sets require managed mode")
	}
	release, err := h.lock(ctx)
	if err != nil {
		return ApplyResult{}, err
	}
	defer release()
	if set.Revision <= 0 || set.Scope != nil && (!validToken(set.Scope.ID) || set.Scope.ID == unscoped) || set.RotationRecovery && (!restore || !set.Partial || set.Scope == nil) {
		return ApplyResult{}, fmt.Errorf("invalid deployment set")
	}
	owner := scopeID(set.Scope)
	query := StatusQuery{}
	if set.Scope != nil {
		query.Scope = owner
	}
	partial := restore && set.Partial
	rejected := []RejectedDeployment{}
	var result ApplyResult
	if partial {
		result.Rejected = &rejected
	}
	// Exclude transient credentials from the persistent identity of an operation.
	digest := setDigest(set)
	h.mu.Lock()
	previous := h.revisions[owner]
	h.mu.Unlock()
	if set.Revision < previous.Revision || set.Revision == previous.Revision && digest == previous.Digest {
		result.Status = h.Status(query)
		result.Revision = previous.Revision
		return result, nil
	}
	if set.Revision == previous.Revision {
		return result, fmt.Errorf("DEPLOYMENT_REVISION_CONFLICT")
	}
	seen := map[string]bool{}
	deploymentIDs := map[string]bool{}
	protected := map[string]bool{}
	routes := map[string]string{}
	h.mu.Lock()
	for id, s := range h.apps {
		if scopeID(s.spec.Scope) != owner || set.RotationRecovery {
			routes[routeKey(s.def)] = id
		}
	}
	h.mu.Unlock()
	candidates := make([]*slot, 0, len(set.Deployments))
	for index, spec := range set.Deployments {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		code := "DEPLOYMENT_SPEC_INVALID"
		var err error
		if existing := h.lookup(spec.AppID); existing != nil && scopeID(existing.spec.Scope) != owner {
			code, err = "APP_OWNED_BY_OTHER_SCOPE", fmt.Errorf("app %s is owned by another scope", spec.AppID)
		}
		if err == nil && (seen[spec.AppID] || deploymentIDs[spec.ID]) {
			code, err = "DEPLOYMENT_DUPLICATE", fmt.Errorf("duplicate deployment %s or app %s", spec.ID, spec.AppID)
		}
		if err == nil && spec.Scope != nil && scopeID(spec.Scope) != owner {
			code, err = "DEPLOYMENT_IDENTITY_CONFLICT", fmt.Errorf("scope does not match set")
		}
		spec.Scope = set.Scope
		if err == nil {
			err = spec.validate(h.backends)
			if err != nil && err.Error() == "ARTIFACT_APP_MISMATCH" {
				code = "ARTIFACT_APP_MISMATCH"
			}
		}
		var s *slot
		if err == nil {
			s, err = h.deploymentSlot(ctx, spec, set.Revision, restore)
		}
		if err == nil {
			key := routeKey(s.def)
			if app := routes[key]; app != "" && app != spec.AppID {
				code, err = "DEPLOYMENT_IDENTITY_CONFLICT", fmt.Errorf("route conflicts with app %s", app)
			} else {
				routes[key] = spec.AppID
			}
		}
		if err != nil {
			if !partial {
				return result, err
			}
			rejected = append(rejected, RejectedDeployment{index, spec.AppID, spec.ID, code, err.Error()})
			protected[spec.AppID] = true
			continue
		}
		seen[spec.AppID], deploymentIDs[spec.ID] = true, true
		candidates = append(candidates, s)
	}
	// A rejected existing entry retains both its route and runtime.
	if partial {
		candidates = h.filterRejectedRoutes(candidates, protected, &rejected, set.Deployments)
	}
	if !set.RotationRecovery {
		h.mu.Lock()
		var removed []string
		for id, s := range h.apps {
			if scopeID(s.spec.Scope) == owner && !seen[id] && !protected[id] {
				removed = append(removed, id)
			}
		}
		h.mu.Unlock()
		sort.Strings(removed)
		// Reconciliation removes the definition and keeps the volume for rollback.
		for _, id := range removed {
			if err := h.remove(id, false); err != nil {
				return result, err
			}
		}
	}
	for _, s := range candidates {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if err := h.availableRoute(s.def); err != nil {
			return result, err
		}
		_ = h.applyCandidate(ctx, s, restore) // Runtime failures are recorded in the deployment status.
	}
	h.mu.Lock()
	h.revisions[owner] = scopeState{set.Revision, digest}
	h.mu.Unlock()
	result.Accepted, result.Revision, result.Status = true, set.Revision, h.Status(query)
	return result, nil
}

func (h *Host) filterRejectedRoutes(candidates []*slot, protected map[string]bool, rejected *[]RejectedDeployment, specs []Deployment) []*slot {
	for {
		filtered := candidates[:0]
		for _, s := range candidates {
			conflict := ""
			for id := range protected {
				if old := h.lookup(id); id != s.def.ID && old != nil && routeKey(old.def) == routeKey(s.def) {
					conflict = id
					break
				}
			}
			if conflict == "" {
				filtered = append(filtered, s)
				continue
			}
			protected[s.def.ID] = true
			for index, spec := range specs {
				if spec.AppID == s.def.ID {
					*rejected = append(*rejected, RejectedDeployment{index, spec.AppID, spec.ID, "DEPLOYMENT_IDENTITY_CONFLICT", "route conflicts with app " + conflict})
					break
				}
			}
		}
		if len(filtered) == len(candidates) {
			return filtered
		}
		candidates = filtered
	}
}

func (h *Host) applyCandidate(ctx context.Context, s *slot, restore bool) error {
	previous := h.lookup(s.def.ID)
	if previous != nil && !s.pinConfig && sameRuntime(previous, s) {
		h.mu.Lock()
		previous.def, previous.spec, previous.revision, previous.cacheHit = s.def, s.spec, s.revision, s.cacheHit
		h.mu.Unlock()
		if s.spec.DesiredState == "running" && s.spec.Activation == "eager" && !s.dormant {
			return h.activate(ctx, previous)
		}
		return nil
	}
	active := s.spec.DesiredState == "running" && s.spec.Activation == "eager" && !s.dormant && s.def.Enabled
	if previous != nil {
		h.mu.Lock()
		active = active || previous.runtime != nil && s.spec.DesiredState == "running" && s.def.Enabled
		h.mu.Unlock()
	}
	var commit func() error
	if s.def.Backend != ExternalService && !s.dormant && !restore {
		commit = func() error { return h.selectRevision(s.spec.Artifact) }
	}
	err := h.switchSlot(ctx, s, active, commit)
	if err != nil {
		if previous == nil {
			h.mu.Lock()
			s.failure, s.failedAt = err, time.Now()
			h.apps[s.def.ID] = s
			h.mu.Unlock()
		}
		return err
	}
	if commit != nil {
		return h.pruneRevisions(s.spec.Artifact)
	}
	return nil
}

func sameRuntime(a, b *slot) bool {
	left, right := a.spec, b.spec
	left.ID, right.ID = "", ""
	left.OperationID, right.OperationID = "", ""
	left.IdleStop, right.IdleStop = nil, nil
	left.DormantAfter, right.DormantAfter = 0, 0
	left.Activation, right.Activation = "", ""
	left.RetryCapacity, right.RetryCapacity = false, false
	return a.dormant == b.dormant && a.def.Root == b.def.Root && a.def.Enabled == b.def.Enabled && reflect.DeepEqual(left, right)
}

func routeKey(d Definition) string {
	if d.Hostname != "" {
		return "host:" + d.Hostname
	}
	return d.BasePath
}

func (h *Host) ApplyDeployment(ctx context.Context, spec Deployment, start bool) (status Status, err error) {
	if h.cfg.Mode != "managed" {
		return Status{}, fmt.Errorf("managed deployment requires managed mode")
	}
	if start {
		spec.DesiredState, spec.Activation = "running", "eager"
	}
	if err := spec.validate(h.backends); err != nil {
		return Status{}, err
	}
	owner := scopeID(spec.Scope)
	if spec.OperationID != "" {
		key := operationKey{owner, spec.OperationID}
		workCtx, work, existing := h.registerDeployment(ctx, key, spec)
		if existing {
			if work.digest != deploymentDigest(spec) {
				return Status{}, fmt.Errorf("OPERATION_CONFLICT")
			}
			select {
			case <-ctx.Done():
				return Status{}, ctx.Err()
			case <-work.done:
				return work.status, work.err
			}
		}
		ctx = workCtx
		defer func() { h.finishDeployment(key, work, status, err) }()
	}
	release, err := h.lock(ctx)
	if err != nil {
		return Status{}, err
	}
	defer release()
	if spec.OperationID != "" {
		h.markRunning(operationKey{owner, spec.OperationID})
	}
	query := StatusQuery{}
	if spec.Scope != nil {
		query.Scope = owner
	}
	if s := h.lookup(spec.AppID); s != nil && scopeID(s.spec.Scope) != owner {
		return Status{}, fmt.Errorf("APP_OWNED_BY_OTHER_SCOPE")
	}
	if spec.OperationID != "" {
		previous, err := h.readOperation(owner, spec.OperationID)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return Status{}, err
		}
		if err == nil {
			if previous.Digest != deploymentDigest(spec) || previous.Kind != "deployment" {
				return Status{}, fmt.Errorf("OPERATION_CONFLICT")
			}
			if previous.State == "succeeded" {
				return h.Status(query), nil
			}
			if previous.State == "failed" && !(spec.RetryCapacity && previous.Error == errCapacity.Error()) {
				return h.Status(query), errors.New(previous.Error)
			}
		}
	}
	operation := Operation{ID: spec.OperationID, ScopeID: owner, AppID: spec.AppID, Kind: "deployment", Digest: deploymentDigest(spec), State: "running", StartedAt: time.Now().UTC()}
	if err := h.putOperation(operation); err != nil {
		return Status{}, err
	}
	next, runErr := h.deploymentSlot(ctx, spec, 0, false)
	if runErr == nil {
		runErr = h.availableRoute(next.def)
	}
	if runErr == nil {
		runErr = h.applyCandidate(ctx, next, false)
	}
	operation.finish(runErr)
	if errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) {
		operation.State = "interrupted"
	}
	status = h.Status(query)
	for _, item := range status.Deployments {
		if item.AppID == spec.AppID {
			operation.Status = &item
			break
		}
	}
	return status, errors.Join(runErr, h.putOperation(operation))
}

func (h *Host) availableRoute(def Definition) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, other := range h.apps {
		if id != def.ID && routeKey(other.def) == routeKey(def) {
			return fmt.Errorf("route conflicts with app %s", id)
		}
	}
	return nil
}

func (h *Host) StopDeployment(ctx context.Context, id string) (Status, error) {
	if h.cfg.Mode != "managed" {
		return Status{}, fmt.Errorf("stop deployment requires managed mode")
	}
	release, err := h.lock(ctx)
	if err != nil {
		return Status{}, err
	}
	defer release()
	s := h.lookup(id)
	if s == nil {
		return Status{}, errNotFound
	}
	h.mu.Lock()
	s.spec.DesiredState = "stopped"
	s.failure = nil
	h.mu.Unlock()
	err = h.stop(s, false)
	return h.Status(StatusQuery{}), err
}

func (h *Host) RemoveDeployment(ctx context.Context, id string, purge bool) (Status, error) {
	if h.cfg.Mode != "managed" {
		return Status{}, fmt.Errorf("remove deployment requires managed mode")
	}
	release, err := h.lock(ctx)
	if err != nil {
		return Status{}, err
	}
	defer release()
	err = h.remove(id, purge)
	return h.Status(StatusQuery{}), err
}

func deploymentDigest(spec Deployment) string {
	spec.RetryCapacity = false
	if spec.Scope != nil {
		scope := *spec.Scope
		scope.Secret = nil
		spec.Scope = &scope
	}
	return jsonDigest(spec)
}

func setDigest(set DeploymentSet) string {
	set.Partial, set.RotationRecovery = false, false
	if set.Scope != nil {
		scope := *set.Scope
		scope.Secret = nil
		set.Scope = &scope
	}
	original := set.Deployments
	set.Deployments = make([]Deployment, len(original))
	for index, spec := range original {
		spec.Scope = nil
		spec.RetryCapacity = false
		set.Deployments[index] = spec
	}
	return jsonDigest(set)
}

func jsonDigest(value any) string {
	data, _ := json.Marshal(value)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type Operation struct {
	ID         string            `json:"operationId"`
	ScopeID    string            `json:"scopeId"`
	AppID      string            `json:"appId"`
	Kind       string            `json:"kind"`
	Digest     string            `json:"request"`
	State      string            `json:"state"`
	Status     *DeploymentStatus `json:"status"`
	Error      string            `json:"error,omitempty"`
	StartedAt  time.Time         `json:"startedAt"`
	FinishedAt *time.Time        `json:"finishedAt,omitempty"`
	Result     json.RawMessage   `json:"result,omitempty"`
	Checkpoint string            `json:"checkpoint,omitempty"`
}

func (op *Operation) finish(err error) {
	now := time.Now().UTC()
	op.FinishedAt = &now
	op.State = "succeeded"
	if err != nil {
		op.State = "failed"
		op.Error = err.Error()
	}
}

func (h *Host) operationPath(scope, id string) (string, error) {
	if !validToken(scope) || !validToken(id) {
		return "", fmt.Errorf("invalid operation identity")
	}
	return filepath.Join(h.cfg.ControlDir, "operations", scope, id+".json"), nil
}

func (h *Host) readOperation(scope, id string) (Operation, error) {
	var op Operation
	path, err := h.operationPath(scope, id)
	if err != nil {
		return op, err
	}
	err = readJSON(path, &op)
	return op, err
}

func (h *Host) putOperation(op Operation) error {
	if op.ID == "" {
		return nil
	}
	file, err := h.operationPath(op.ScopeID, op.ID)
	if err != nil {
		return err
	}
	data, err := json.Marshal(op)
	if err != nil {
		return err
	}
	return atomicWrite(file, data)
}

func (h *Host) recoverOperations() error {
	root := filepath.Join(h.cfg.ControlDir, "operations")
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if entry.IsDir() || filepath.Ext(path) != ".json" {
			return nil
		}
		var op Operation
		if err := readJSON(path, &op); err != nil {
			return err
		}
		if op.State != "running" {
			return nil
		}
		op.State = "interrupted"
		return h.putOperation(op)
	})
}

func (h *Host) capacityPolicy(enabled *bool) (bool, error) {
	if enabled != nil {
		data, err := json.Marshal(map[string]bool{"evictIdleOnCapacity": *enabled})
		if err != nil {
			return false, err
		}
		if err := atomicWrite(filepath.Join(h.cfg.ControlDir, "capacity-policy.json"), data); err != nil {
			return false, err
		}
		h.mu.Lock()
		h.cfg.EvictIdleOnCapacity = *enabled
		h.mu.Unlock()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cfg.EvictIdleOnCapacity, nil
}

func (h *Host) restoreCapacityPolicy() error {
	var policy struct {
		EvictIdleOnCapacity *bool `json:"evictIdleOnCapacity"`
	}
	err := readJSON(filepath.Join(h.cfg.ControlDir, "capacity-policy.json"), &policy)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if policy.EvictIdleOnCapacity != nil {
		h.mu.Lock()
		h.cfg.EvictIdleOnCapacity = *policy.EvictIdleOnCapacity
		h.mu.Unlock()
	}
	return nil
}
