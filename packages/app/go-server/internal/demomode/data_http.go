package demomode

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
)

const dataResource = "demoMode.data"

// StartWorkers attaches background imports and resets to the application lifetime.
func (s *Service) StartWorkers(parent context.Context) {
	if !s.Enabled() {
		return
	}
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	if s.jobContext == nil {
		s.jobContext, s.stopJobs = context.WithCancel(parent)
		if s.dataset != nil {
			s.jobs.Add(1)
			go func() {
				defer s.jobs.Done()
				s.runSchedule(s.jobContext)
			}()
		}
	}
}

// StopWorkers cancels active imports and waits for their durable state to settle.
func (s *Service) StopWorkers() {
	if !s.Enabled() {
		return
	}
	s.jobsMu.Lock()
	if s.stopJobs != nil {
		s.stopJobs()
	}
	s.jobsMu.Unlock()
	s.jobs.Wait()
}

func (s *Service) startDataset(ctx context.Context, operation, actor, lang string) error {
	if s.dataset == nil {
		return demoError(apierror.NotFoundStatus, "DEMO_DATA_UNAVAILABLE", "This application provides no demo data.")
	}
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	if s.jobContext == nil || s.jobContext.Err() != nil {
		return fmt.Errorf("demo background workers are unavailable")
	}
	o, err := s.claimDataset(ctx, operation, actor, lang)
	if err != nil {
		return err
	}
	s.jobs.Add(1)
	go func() {
		defer s.jobs.Done()
		if err := s.executeDataset(s.jobContext, operation, o); err != nil {
			slog.Warn("Demo dataset operation failed", "operation", operation, "dataset", o.DatasetID)
		}
	}()
	return nil
}

// DatasetStatus returns the status fields that can be displayed in the CLI.
func (s *Service) DatasetStatus(ctx context.Context) (map[string]any, error) {
	status, err := s.datasetStatus(ctx, false)
	if err != nil {
		return nil, err
	}
	result := make(map[string]any, 7)
	for _, field := range [...]string{"available", "datasetId", "present", "state", "language", "counts", "failure"} {
		result[field] = status[field]
	}
	return result, nil
}

func (s *Service) datasetStatus(ctx context.Context, disclosePasswords bool) (map[string]any, error) {
	var dataset *Dataset
	if s != nil {
		dataset = s.dataset
	}
	accounts := []Account{}
	languages := []string{}
	accountsByLanguage := map[string][]Account{}
	counts := map[string]int{}
	result := map[string]any{
		"available": dataset != nil, "datasetId": nil, "present": false, "languages": languages,
		"state": nil, "language": nil, "createdAt": nil, "finishedAt": nil, "records": 0,
		"counts": counts, "accounts": accounts, "accountsByLanguage": accountsByLanguage,
		"operation": nil, "importing": nil, "failure": nil, "enabled": s.Enabled(),
		"model": map[string]any{"enabled": false, "service": nil},
	}
	if s.Enabled() && s.db != nil {
		_, name, err := s.modelBinding(ctx)
		if err != nil {
			return nil, err
		}
		if name != "" {
			result["model"] = map[string]any{"enabled": true, "service": name}
		}
	}
	if dataset == nil {
		return result, nil
	}
	result["datasetId"] = s.dataset.ID
	result["languages"] = s.dataset.Languages
	for _, lang := range s.dataset.Languages {
		list := []Account{}
		if s.dataset.Accounts != nil {
			list = append(list, s.dataset.Accounts(lang)...)
		}
		if !disclosePasswords {
			for i := range list {
				list[i].Password = ""
			}
		}
		accountsByLanguage[lang] = list
	}
	r, err := s.getDataset(ctx)
	if err != nil || r.state == "" {
		return result, err
	}
	result["state"], result["present"] = r.state, r.state == "ready"
	if r.lang.Valid {
		result["language"] = r.lang.String
	}
	for key, value := range map[string]any{"createdAt": r.created, "finishedAt": r.finished} {
		if date := instant(value); !date.IsZero() {
			result[key] = date.UTC().Format("2006-01-02T15:04:05.000Z")
		}
	}
	if r.stale(time.Now()) {
		result["state"] = "failed"
		result["failure"] = map[string]string{"code": "DEMO_DATA_INTERRUPTED", "message": "The demo data operation was interrupted."}
	} else if r.active() {
		result["operation"] = r.operation.String
		percent := r.percent
		if r.operation.String == "reset" {
			if r.state == "clearing" {
				percent = percent * 30 / 100
			} else {
				percent = 30 + percent*70/100
			}
		}
		result["importing"] = map[string]int{"percent": percent}
	} else if len(r.failure) > 0 && json.Valid(r.failure) {
		result["failure"] = json.RawMessage(r.failure)
	}
	summary, err := s.recordCounts(ctx)
	if err != nil {
		return nil, err
	}
	total := 0
	for name, count := range summary {
		switch {
		case name == trackedUser:
			counts["accounts"] = count
			if r.state == "ready" && r.lang.Valid {
				result["accounts"] = accountsByLanguage[r.lang.String]
			}
		case name != trackedAssignment && name != trackedPermissionSet:
			counts[name] = count
		}
		total += count
	}

	result["records"] = total
	if r.state == "ready" && s.dataset.Counts != nil {
		custom, err := s.customCounts(ctx, r)
		if err != nil {
			return nil, err
		}
		if custom != nil {
			result["counts"] = custom
		}
	}
	return result, nil
}

func (s *Service) recordCounts(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT "collection",COUNT(*) FROM "demo_mode_records" WHERE "dataset_id"=? GROUP BY "collection"`, s.dataset.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]int{}
	for rows.Next() {
		var name string
		var count int
		if err := rows.Scan(&name, &count); err != nil {
			return nil, err
		}
		counts[name] = count
	}
	return counts, rows.Err()
}

func (s *Service) customCounts(ctx context.Context, r datasetRow) (map[string]int, error) {
	operation := &DatasetOperation{DatasetID: s.dataset.ID, Language: r.lang.String, ActorID: r.actor.String, StartedAt: instant(r.created), DB: s.db, location: s.schedule.location}
	if len(r.data) != 0 {
		if err := json.Unmarshal(r.data, &operation.data); err != nil {
			return nil, err
		}
	}
	return s.dataset.Counts(ctx, operation)
}

func (s *Service) registerData(mux *http.ServeMux, h *host.Host) {
	if h.Authz == nil || h.Permissions == nil {
		return
	}
	read := authorization.ActionAccess(dataResource, "read")
	manage := authorization.ActionAccess(dataResource, "manage")
	for _, route := range []struct{ method, path, operation string }{
		{"GET", "", ""}, {"POST", "/import", "import"}, {"POST", "/clear", "clear"}, {"POST", "/reset", "reset"}, {"POST", "/resetWithPassphrase", "passphrase"},
	} {
		mux.HandleFunc(route.method+" /api/demoMode/data"+route.path, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			p, err := h.Permissions(r)
			if err != nil {
				return err
			}
			ctx := r.Context()
			if !s.Enabled() {
				return demoError(apierror.NotFoundStatus, "DEMO_MODE_REQUIRED", "Demo management is unavailable in this deployment.")
			}
			passwordSession := p.IsCredential() || s.PasswordSession != nil && s.PasswordSession(r)
			if route.operation != "" && route.operation != "passphrase" && !passwordSession {
				return demoError(apierror.PermissionDenied, "DEMO_PASSWORD_REQUIRED", "Sign in with a password to manage demo data or configuration.")
			}
			if err := p.Require(ctx, read); err != nil {
				return err
			}
			canManage := passwordSession && p.Can(ctx, manage)
			if route.operation != "" && route.operation != "passphrase" && !canManage {
				return demoError(apierror.PermissionDenied, "DEMO_DATA_ACCESS_REQUIRED", "Demo data access is required.")
			}
			if route.operation != "" && s.PreferenceOrigin != nil {
				if err := s.PreferenceOrigin(r); err != nil {
					return err
				}
			}
			operation, lang := route.operation, ""
			operationCtx := context.WithValue(ctx, requestKey{}, (*requestState)(nil))
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
			switch operation {
			case "import", "reset":
				var input struct {
					Language string `json:"language"`
				}
				if err := decoder.Decode(&input); err != nil && err != io.EOF || len(input.Language) > 16 {
					return demoError(apierror.InvalidArgument, "DEMO_DATA_LANGUAGE", "Invalid demo dataset language.")
				}
				lang = input.Language
			case "passphrase":
				if p.IsCredential() {
					return demoError(apierror.PermissionDenied, "API_KEY_SESSION_FORBIDDEN", "This operation requires a signed-in session.")
				}
				var input struct {
					Password string `json:"password"`
				}
				decoder.DisallowUnknownFields()
				if err := decoder.Decode(&input); err != nil || input.Password == "" || decoder.Decode(new(any)) != io.EOF {
					return demoError(apierror.InvalidArgument, "DEMO_RESET_INVALID", "A reset passphrase is required.")
				}
				if err := s.verifyResetPassphrase(operationCtx, input.Password); err != nil {
					return err
				}
				operation = "reset"
			}
			if operation != "" {
				actor := p.Principal().ID
				if operation == "clear" {
					err = s.RunDataset(operationCtx, operation, actor, lang)
				} else {
					err = s.startDataset(operationCtx, operation, actor, lang)
				}
				if err != nil {
					return err
				}
			}
			view, err := s.datasetStatus(ctx, canManage)
			if err != nil {
				return err
			}
			view["canManage"] = canManage
			view["canResetWithPassphrase"] = s.resetPassphrase != ""
			writeData(w, view)
			return nil
		}))
	}
}

func (s *Service) verifyResetPassphrase(ctx context.Context, supplied string) error {
	if s.resetPassphrase == "" {
		return demoError(apierror.FailedPrecondition, "DEMO_RESET_DISABLED", "Passphrase reset is disabled.")
	}
	if _, err := s.db.ExecContext(ctx, s.insertIfMissing(`INSERT INTO "demo_mode_configuration" ("id","revision","value") VALUES ('resetAttempts',0,'{}')`, "id", "id")); err != nil {
		return err
	}
	type attempts struct {
		Failures    int   `json:"failures"`
		LockedUntil int64 `json:"lockedUntil"`
	}
	expected := sha256.Sum256([]byte(s.resetPassphrase))
	provided := sha256.Sum256([]byte(supplied))
	valid := subtle.ConstantTimeCompare(expected[:], provided[:]) == 1
	locked := demoError(apierror.FailedPrecondition, "DEMO_RESET_LOCKED", "Passphrase reset is temporarily locked.")
	for {
		var revision int64
		var value []byte
		if err := s.db.QueryRowContext(ctx, `SELECT "revision","value" FROM "demo_mode_configuration" WHERE "id"='resetAttempts'`).Scan(&revision, &value); err != nil {
			return err
		}
		var state attempts
		if err := json.Unmarshal(value, &state); err != nil {
			return err
		}
		now := time.Now()
		if state.LockedUntil > now.UnixMilli() {
			return locked
		}
		if valid || state.LockedUntil != 0 {
			state = attempts{}
		}
		if !valid {
			state.Failures++
			if state.Failures >= 5 {
				state.LockedUntil = now.Add(15 * time.Minute).UnixMilli()
			}
		}
		updated, _ := json.Marshal(state)
		result, err := s.db.ExecContext(ctx, `UPDATE "demo_mode_configuration" SET "revision"="revision"+1,"value"=? WHERE "id"='resetAttempts' AND "revision"=?`, string(updated), revision)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count == 0 {
			continue
		}
		if state.LockedUntil != 0 {
			return locked
		}
		if !valid {
			return demoError(apierror.FailedPrecondition, "DEMO_RESET_INVALID", "Incorrect reset passphrase.")
		}
		return nil
	}
}
