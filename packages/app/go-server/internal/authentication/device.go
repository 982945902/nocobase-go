package authentication

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"nocobase.local/server/internal/apierror"
)

const (
	deviceGrantType    = "urn:ietf:params:oauth:grant-type:device_code"
	deviceAlphabet     = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	deviceUserAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
)

type deviceRequest struct {
	ClientID   *string `json:"client_id"`
	UserID     *string `json:"user_id"`
	Scope      *string `json:"scope"`
	GrantType  *string `json:"grant_type"`
	DeviceCode *string `json:"device_code"`
	UserCode   *string `json:"userCode"`
}

type deviceFault struct {
	status            int
	code, description string
}

func (e deviceFault) write(w http.ResponseWriter) {
	respond(w, e.status, map[string]string{"error": e.code, "error_description": e.description})
}

var (
	unknownDeviceCode      = deviceFault{400, "invalid_grant", "Invalid device code"}
	unknownDeviceUserCode  = deviceFault{400, "invalid_request", "Invalid user code"}
	wrongDeviceClient      = deviceFault{400, "invalid_client", "Invalid client ID"}
	deviceSlowDown         = deviceFault{400, "slow_down", "Polling too frequently"}
	deviceExpired          = deviceFault{400, "expired_token", "Device code has expired"}
	deviceUserCodeExpired  = deviceFault{400, "expired_token", "User code has expired"}
	deviceServerError      = deviceFault{500, "server_error", "Device authorization failed"}
	deviceAlreadyProcessed = deviceFault{400, "invalid_request", "Device code already processed"}
)

func (s *Service) registerDevices(mux *http.ServeMux) {
	for _, route := range []struct {
		pattern string
		review  bool
		handle  func(http.ResponseWriter, *http.Request, *devicePolicy)
	}{
		{"POST /api/auth/device/code", false, s.issueDeviceCode},
		{"POST /api/auth/device/token", false, s.exchangeDeviceCode},
		{"GET /api/auth/device", true, s.verifyDeviceCode},
		{"POST /api/auth/device/approve", true, s.decideDeviceCode("approve", "approved")},
		{"POST /api/auth/device/deny", true, s.decideDeviceCode("deny", "denied")},
	} {
		mux.HandleFunc(route.pattern, func(w http.ResponseWriter, r *http.Request) {
			policy, err := s.devicePolicy(r.Context())
			if err != nil {
				deviceServerError.write(w)
				return
			}
			if policy == nil || r.Method == http.MethodHead {
				http.NotFound(w, r)
				return
			}
			limits, err := s.currentPolicy(r.Context(), s.db)
			if err != nil {
				deviceServerError.write(w)
				return
			}
			if r.URL.Path == "/api/auth/device" {
				limits.limitWindow, limits.limitMax = policy.lifetime, 5
			}
			if !s.allowAttempt(w, r, limits) {
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Pragma", "no-cache")
			if r.Method == http.MethodPost && !s.checkOrigin(w, r, false) {
				return
			}
			if route.review && s.options.CheckDeviceAPIKey != nil {
				key, err := s.options.CheckDeviceAPIKey(r)
				if err != nil {
					apierror.Write(w, r, err)
					return
				}
				if key {
					reject(w, http.StatusForbidden, "API_KEY_SESSION_FORBIDDEN", "A device sign-in is approved only from a signed-in session.")
					return
				}
			}
			route.handle(w, r, policy)
		})
	}
}

func decodeDeviceRequest(w http.ResponseWriter, r *http.Request) (*deviceRequest, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	input := &deviceRequest{}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch media {
	case "application/json":
		if decodeAuthJSON(r, &input) == nil && input != nil {
			return input, true
		}
	case "application/x-www-form-urlencoded":
		if r.ParseForm() != nil {
			break
		}
		for _, field := range []struct {
			name        string
			destination **string
		}{
			{"client_id", &input.ClientID}, {"user_id", &input.UserID}, {"scope", &input.Scope},
			{"grant_type", &input.GrantType}, {"device_code", &input.DeviceCode}, {"userCode", &input.UserCode},
		} {
			for _, value := range r.PostForm[field.name] {
				if value == "" {
					continue
				}
				if *field.destination != nil {
					deviceFault{400, "invalid_request", field.name + " must not be repeated"}.write(w)
					return nil, false
				}
				*field.destination = &value
			}
		}
		return input, true
	}
	deviceFault{400, "invalid_request", "Invalid request data"}.write(w)
	return nil, false
}

func randomDeviceCode(alphabet string, size int) string {
	var random [64]byte
	var result strings.Builder
	result.Grow(size)
	limit := 256 - 256%len(alphabet)
	for result.Len() < size {
		rand.Read(random[:])
		for _, value := range random {
			if int(value) < limit {
				result.WriteByte(alphabet[int(value)%len(alphabet)])
				if result.Len() == size {
					break
				}
			}
		}
	}
	return result.String()
}

func (s *Service) issueDeviceCode(w http.ResponseWriter, r *http.Request, policy *devicePolicy) {
	input, ok := decodeDeviceRequest(w, r)
	if !ok {
		return
	}
	client := callbackValue(input.ClientID)
	if client == "" {
		deviceFault{400, "invalid_request", "client_id is required"}.write(w)
		return
	}
	if !slices.Contains(policy.clients, client) {
		wrongDeviceClient.write(w)
		return
	}
	if utf8.RuneCountInString(client) > 255 || utf8.RuneCountInString(callbackValue(input.UserID)) > 64 {
		deviceFault{400, "invalid_request", "Invalid device authorization parameters"}.write(w)
		return
	}
	if callbackValue(input.UserID) == "" {
		input.UserID = nil
	}
	if callbackValue(input.Scope) == "" {
		input.Scope = nil
	}
	expires := s.dateValue(s.now().Add(policy.lifetime))
	for range 3 {
		id, err := s.generateID()
		if err != nil {
			deviceServerError.write(w)
			return
		}
		code := randomDeviceCode(deviceAlphabet, 40)
		userCode := randomDeviceCode(deviceUserAlphabet, 8)
		query := `INSERT INTO "device_code"
			("id", "device_code", "user_code", "user_id", "expires_at", "status", "polling_interval", "client_id", "scope")
			VALUES (?, ?, ?, ?, ?, 'pending', ?, ?, ?)`
		if !s.mysql && !s.oracle {
			query += ` ON CONFLICT DO NOTHING`
		}
		result, err := s.db.ExecContext(r.Context(), query,
			id, code, userCode, input.UserID, expires, policy.interval.Milliseconds(), client, input.Scope)
		if s.duplicateWrite(err) {
			continue
		}
		if err != nil {
			deviceServerError.write(w)
			return
		}
		created, err := result.RowsAffected()
		if err != nil {
			deviceServerError.write(w)
			return
		}
		if created == 0 {
			continue
		}
		verification, complete := s.deviceVerificationURLs(r, policy.verificationURI, userCode)
		respond(w, http.StatusOK, map[string]any{
			"device_code": code, "user_code": userCode, "verification_uri": verification, "verification_uri_complete": complete,
			"expires_in": policy.lifetime / time.Second, "interval": policy.interval / time.Second,
		})
		return
	}
	deviceFault{500, "server_error", "Failed to generate a unique device code"}.write(w)
}

func (s *Service) exchangeDeviceCode(w http.ResponseWriter, r *http.Request, policy *devicePolicy) {
	input, ok := decodeDeviceRequest(w, r)
	if !ok {
		return
	}
	if callbackValue(input.GrantType) != deviceGrantType || input.DeviceCode == nil || input.ClientID == nil {
		deviceFault{400, "invalid_request", "Invalid device token request"}.write(w)
		return
	}
	if !slices.Contains(policy.clients, *input.ClientID) {
		wrongDeviceClient.write(w)
		return
	}
	session, scope, fault, err := s.redeemDeviceCode(r, *input.DeviceCode, *input.ClientID)
	if err != nil {
		deviceServerError.write(w)
		return
	}
	if fault != nil {
		fault.write(w)
		return
	}
	respond(w, http.StatusOK, map[string]any{
		"access_token": session.Token, "token_type": "Bearer", "expires_in": max(0, session.ExpiresAt.Sub(s.now())/time.Second), "scope": scope,
	})
}

func (s *Service) verifyDeviceCode(w http.ResponseWriter, r *http.Request, policy *devicePolicy) {
	ctx := r.Context()
	query := r.URL.Query()
	if !query.Has("user_code") {
		reject(w, http.StatusBadRequest, "VALIDATION_ERROR", "[query.user_code] Invalid input: expected string, received undefined")
		return
	}
	code := query.Get("user_code")
	grant, err := s.deviceGrantByUserCode(ctx, code)
	if err != nil {
		deviceServerError.write(w)
		return
	}
	if grant == nil {
		unknownDeviceUserCode.write(w)
		return
	}
	if grant.expires.Before(s.now()) {
		deviceUserCodeExpired.write(w)
		return
	}
	identity, err := s.Identity(ctx, r.Header)
	if err != nil {
		deviceServerError.write(w)
		return
	}
	if identity != nil && !grant.userID.Valid && grant.status == "pending" {
		grant, err = s.claimDeviceCode(ctx, grant, identity.UserID)
		if err != nil {
			deviceServerError.write(w)
			return
		}
		if grant == nil {
			unknownDeviceUserCode.write(w)
			return
		}
		if grant.expires.Before(s.now()) {
			deviceUserCodeExpired.write(w)
			return
		}
	}
	answer := map[string]any{"user_code": code, "status": grant.status}
	if identity != nil && grant.userID.Valid && grant.userID.String == identity.UserID {
		if grant.clientID.Valid {
			answer["client_id"] = grant.clientID.String
		} else {
			answer["client_id"] = nil
		}
		if grant.scope.Valid {
			answer["scope"] = grant.scope.String
		} else {
			answer["scope"] = nil
		}
	}
	respond(w, http.StatusOK, answer)
}

func (s *Service) decideDeviceCode(action, state string) func(http.ResponseWriter, *http.Request, *devicePolicy) {
	return func(w http.ResponseWriter, r *http.Request, _ *devicePolicy) {
		input, ok := decodeDeviceRequest(w, r)
		if !ok {
			return
		}
		if input.UserCode == nil {
			deviceFault{400, "invalid_request", "userCode is required"}.write(w)
			return
		}
		ctx := r.Context()
		identity, err := s.Identity(ctx, r.Header)
		if err != nil {
			deviceServerError.write(w)
			return
		}
		if identity == nil {
			deviceFault{401, "unauthorized", "Authentication required"}.write(w)
			return
		}
		grant, err := s.deviceGrantByUserCode(ctx, *input.UserCode)
		if err != nil {
			deviceServerError.write(w)
			return
		}
		switch {
		case grant == nil:
			unknownDeviceUserCode.write(w)
		case grant.expires.Before(s.now()):
			deviceUserCodeExpired.write(w)
		case grant.status != "pending":
			deviceAlreadyProcessed.write(w)
		case !grant.userID.Valid || grant.userID.String == "":
			deviceFault{400, "invalid_request", "Device code has not been claimed by a verifying session; call `GET /device` with the `user_code` while signed in before approving or denying"}.write(w)
		case grant.userID.String != identity.UserID:
			deviceFault{403, "access_denied", "You are not authorized to " + action + " this device authorization"}.write(w)
		default:
			result, err := s.db.ExecContext(ctx, `UPDATE "device_code" SET "status" = ?
				WHERE "id" = ? AND "user_id" = ? AND "status" = 'pending' AND "expires_at" >= ?`, state, grant.id, identity.UserID, s.dateValue(s.now()))
			if err != nil {
				deviceServerError.write(w)
				return
			}
			changed, err := result.RowsAffected()
			switch {
			case err != nil:
				deviceServerError.write(w)
			case changed == 1:
				respond(w, http.StatusOK, map[string]bool{"success": true})
			case grant.expires.Before(s.now()):
				deviceUserCodeExpired.write(w)
			default:
				deviceAlreadyProcessed.write(w)
			}
		}
	}
}

func scanDeviceGrant(row *sql.Row) (*deviceGrant, error) {
	var grant deviceGrant
	err := row.Scan(&grant.id, &grant.userCode, &grant.userID, &grant.expires, &grant.status,
		&grant.lastPolledRaw, &grant.interval, &grant.clientID, &grant.scope)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if grant.lastPolledRaw != nil {
		if err := grant.lastPolled.Scan(grant.lastPolledRaw); err != nil {
			return nil, err
		}
	}
	return &grant, nil
}
