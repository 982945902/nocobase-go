package reporouter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"

	"nocobase.local/server/internal/audit"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/repoinput"
	"nocobase.local/server/internal/submission"
)

// Idempotency enables business-transaction receipts on exposed mutations.
// The host supplies a stable application-scoped principal identifier.
type Idempotency struct {
	Required  bool
	Principal func(*http.Request) (string, error)
}

type mutationObserverKey struct{}

// WithMutationObserver lets trusted middleware receive the written record's
// unique locator independently of the response projection, including on replay.
// The observer runs only after a committed mutation or an authorized replay.
func WithMutationObserver(ctx context.Context, observer func(json.RawMessage)) context.Context {
	return context.WithValue(ctx, mutationObserverKey{}, observer)
}

type receipt struct {
	Policy  string          `json:"policy"`
	Locator json.RawMessage `json:"locator,omitempty"`
	Data    json.RawMessage `json:"data"`
}

func (e endpoint) write(w http.ResponseWriter, r *http.Request, resolved ResolvedPolicy, input object) error {
	policy := resolved.Policy
	action := e.target.Action
	key := r.Header.Get("Idempotency-Key")
	protected := e.idempotency != nil && (e.idempotency.Required || key != "")
	var principal string
	if protected {
		var err error
		principal, err = e.idempotency.Principal(r)
		if err != nil {
			return err
		}
		if principal == "" {
			return routeError(403, "PRINCIPAL_REQUIRED", "An authenticated principal is required.")
		}
		if rule := writeRule(policy, action); rule == nil || rule.Deny {
			return routeError(403, "WRITE_FORBIDDEN", "This write is not permitted.")
		}
		if key == "" {
			return routeError(400, "OPERATION_KEY_REQUIRED", "Standard writes require an Idempotency-Key header.")
		}
	} else if key != "" {
		return routeError(400, "IDEMPOTENCY_UNAVAILABLE", "This server has not enabled operation receipts.")
	}
	if !protected {
		req, scope, err := applyPolicy(e.repository, policy, action, input)
		if err != nil {
			return err
		}
		result, err := e.repository.ExecuteScoped(r.Context(), req, scope)
		if err != nil {
			return err
		}
		if scope := audit.ScopeFrom(r.Context()); scope != nil && result.Identity != nil {
			scope.Value = result.Identity
		}
		if observer, _ := r.Context().Value(mutationObserverKey{}).(func(json.RawMessage)); observer != nil && result.Identity != nil {
			locator, err := json.Marshal(result.Identity)
			if err == nil {
				observer(locator)
			}
		}
		data := mutationData(action, result)
		if e.file != nil {
			if err := e.file.decorate(obj(data)["record"]); err != nil {
				return err
			}
		}
		return writeJSON(w, data)
	}
	digest, err := receiptPolicyDigest(resolved)
	if err != nil {
		return err
	}
	target := "new"
	if action != repoinput.CreateOne {
		target, err = submission.Digest(input["filter"])
		if err != nil {
			return err
		}
	}
	operation := e.target.Repository + "/" + string(action) + "/" + target
	saved, replayed, err := submission.Execute(r.Context(), e.repository.Database(), key, principal, operation, input,
		func(saved receipt) error { return e.checkReplay(r, policy, input, digest, saved) },
		func(tx *sql.Tx) (receipt, error) {
			req, scope, err := applyPolicy(e.repository, policy, action, input)
			if err != nil {
				return receipt{}, err
			}
			result, err := e.repository.ExecuteTx(r.Context(), tx, req, scope)
			if err != nil {
				return receipt{}, err
			}
			data := mutationData(action, result)
			if action == repoinput.DeleteOne && !openRead(policy.Read) {
				data = object{"deleted": true}
			}
			encoded, err := json.Marshal(data)
			if err != nil {
				return receipt{}, err
			}
			var locator []byte
			if result.Identity != nil {
				locator, err = json.Marshal(result.Identity)
			}
			return receipt{digest, locator, encoded}, err
		},
	)
	if err != nil {
		return err
	}
	if scope := audit.ScopeFrom(r.Context()); scope != nil && !replayed && len(saved.Locator) != 0 {
		var identity repoinput.Object
		decoder := json.NewDecoder(bytes.NewReader(saved.Locator))
		decoder.UseNumber()
		if decoder.Decode(&identity) == nil {
			scope.Value = identity
		}
	}
	if observer, _ := r.Context().Value(mutationObserverKey{}).(func(json.RawMessage)); observer != nil && len(saved.Locator) != 0 {
		observer(saved.Locator)
	}
	w.Header().Set("Idempotency-Replayed", strconv.FormatBool(replayed))
	if e.file != nil {
		var data object
		decoder := json.NewDecoder(bytes.NewReader(saved.Data))
		decoder.UseNumber()
		if err := decoder.Decode(&data); err != nil {
			return err
		}
		if err := e.file.decorate(data["record"]); err != nil {
			return err
		}
		return writeJSON(w, data)
	}
	return writeJSON(w, saved.Data)
}

func mutationData(action repoinput.Action, result collection.Result) any {
	if action == repoinput.DeleteOne {
		return result.Data
	}
	targets := result.CreatedTargets
	if targets == nil {
		targets = []collection.CreatedTarget{}
	}
	data := object{"record": result.Data, "createdTargets": targets}
	if result.Version != nil {
		data["version"] = result.Version
	}
	return data
}

func openRead(read *ReadRule) bool {
	return read != nil && read.All && !read.Deny && read.Scope == nil && read.Fields == nil && read.Relations == nil
}

func receiptPolicyDigest(resolved ResolvedPolicy) (string, error) {
	if resolved.Digest != "" {
		return resolved.Digest, nil
	}
	encoded, err := json.Marshal(resolved.Policy)
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256(encoded)
	return hex.EncodeToString(hash[:]), nil
}

func (e endpoint) checkReplay(r *http.Request, policy Policy, input object, digest string, saved receipt) error {
	read := policy.Read
	if saved.Policy != digest {
		return routeError(403, "REPLAY_FORBIDDEN", "Permissions have changed since this operation.")
	}
	if read == nil || read.Deny {
		return routeError(403, "REPLAY_FORBIDDEN", "The result is no longer visible.")
	}
	if e.target.Action == repoinput.DeleteOne || openRead(read) {
		return nil
	}
	var original struct {
		Record json.RawMessage `json:"record"`
	}
	if err := json.Unmarshal(saved.Data, &original); err != nil {
		return err
	}
	if len(original.Record) == 0 || len(saved.Locator) == 0 {
		return routeError(403, "REPLAY_FORBIDDEN", "The result cannot be checked for current visibility.")
	}
	var locator object
	decoder := json.NewDecoder(bytes.NewReader(saved.Locator))
	decoder.UseNumber()
	if err := decoder.Decode(&locator); err != nil {
		return err
	}
	filter, err := repoinput.NormalizeFilter(locator, e.repository.Input(), nil)
	if err != nil {
		return err
	}
	req, _, err := applyPolicy(e.repository, policy, e.target.Action, input)
	if err != nil {
		return err
	}
	lookup := repoinput.Request{Action: repoinput.FindOne, Filter: andFilters(filter, read.Scope), Select: req.Select}
	record, err := e.repository.Execute(r.Context(), lookup)
	if err != nil {
		return err
	}
	var prior object
	decoder = json.NewDecoder(bytes.NewReader(original.Record))
	decoder.UseNumber()
	if err := decoder.Decode(&prior); err != nil {
		return err
	}
	serialized, err := json.Marshal(record)
	if err != nil {
		return err
	}
	canonicalPrior, err := json.Marshal(prior)
	if err != nil {
		return err
	}
	if record == nil || !bytes.Equal(serialized, canonicalPrior) {
		return routeError(403, "REPLAY_FORBIDDEN", "The result is no longer visible.")
	}
	return nil
}
