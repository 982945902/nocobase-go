package runners

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/roster"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/realtime"
)

type object = map[string]any

type service struct {
	h      *host.Host
	revoke func(context.Context, *host.Host, string) error
}

func Register(mux *http.ServeMux, h *host.Host, revoke ...func(context.Context, *host.Host, string) error) error {
	s := &service{h: h}
	if len(revoke) > 0 {
		s.revoke = revoke[0]
	}
	mux.HandleFunc("POST /api/agents/runners/register", apierror.HandlerFunc(s.register))
	mux.HandleFunc("POST /api/agents/runners/heartbeat", apierror.HandlerFunc(s.heartbeat))
	mux.HandleFunc("POST /api/agents/runners/workspaces", apierror.HandlerFunc(s.reportWorkspaces))
	mux.HandleFunc("POST /api/agents/runners/diagnostics/{requestId}", apierror.HandlerFunc(s.diagnosticsUpload))
	s.adminRoutes(mux, "/api/me/agents/runners", true)
	s.adminRoutes(mux, "/api/settings/agents/runners", false)
	if h.Sockets != nil {
		_, err := h.Sockets.RegisterTopic("agents:runners", realtime.TopicOptions{Authenticated: true})
		return err
	}
	return nil
}

const timeLayout = "2006-01-02T15:04:05.000Z"

func timestamp(t time.Time) string { return t.UTC().Format(timeLayout) }
func nowText() string              { return timestamp(time.Now()) }
func hash(value string) string     { return fmt.Sprintf("%x", sha256.Sum256([]byte(value))) }
func fillRandom(b []byte)          { rand.Read(b) }
func credential(prefix string) string {
	var b [32]byte
	fillRandom(b[:])
	return prefix + base64.RawURLEncoding.EncodeToString(b[:])
}
func id() string { return fmt.Sprintf("%012x%s", time.Now().UnixMilli(), credential("")) }

func (s *service) generateID() (string, error) {
	if s.h.GenerateID != nil {
		return s.h.GenerateID()
	}
	return id(), nil
}
func fail(status apierror.Status, reason, message string) error {
	return apierror.New(apierror.Options{Status: status, Reason: reason, Domain: "agents", Message: message})
}
func invalid(message string) error {
	return fail(apierror.InvalidArgument, "INVALID_ARGUMENT", message)
}
func notFound() error { return fail(apierror.NotFoundStatus, "NOT_FOUND", "Runner not found.") }
func badToken() error {
	return fail(apierror.Unauthenticated, "REGISTRATION_TOKEN_INVALID", "The registration token is unknown, used or expired. Create a new one.")
}
func revoked() error {
	return fail(apierror.Unauthenticated, "RUNNER_REVOKED", "This runner was revoked. Register it again to use it.")
}
func text(value any) string    { result, _ := value.(string); return result }
func mapping(value any) object { result, _ := value.(map[string]any); return result }
func array(value any) []any {
	result, _ := value.([]any)
	if result == nil {
		return []any{}
	}
	return result
}
func integer(value any) (int, bool) {
	n, ok := value.(float64)
	return int(n), ok && n == float64(int(n))
}
func jsonValue(v any) any {
	if v == nil {
		return nil
	}
	out, _ := json.Marshal(v)
	return string(out)
}
func decoded(raw sql.NullString) any {
	if !raw.Valid {
		return nil
	}
	var value any
	_ = json.Unmarshal([]byte(raw.String), &value)
	return value
}
func nullable(s sql.NullString) any {
	if s.Valid {
		return s.String
	}
	return nil
}
func optionalTimestamp(v database.UTCDateTime) any {
	if v == "" {
		return nil
	}
	return string(v)
}

func nonnil(v any, fallback any) any {
	if v == nil {
		return fallback
	}
	return v
}
func input(w http.ResponseWriter, r *http.Request) (object, error) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<20)
	var value object
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&value); err != nil || value == nil || decoder.Decode(new(any)) != io.EOF {
		return nil, invalid("The request body must be a JSON object.")
	}
	return value, nil
}
func send(w http.ResponseWriter, status int, v any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(v)
}
func data(w http.ResponseWriter, v any) error { return send(w, http.StatusOK, object{"data": v}) }
func SupportsProtocol(protocol int) bool      { return protocol >= 3 && protocol <= 18 }

func statusOf(protocol int) string {
	if !SupportsProtocol(protocol) {
		return "upgrade_required"
	}
	return "online"
}
func (s *service) changed(ctx context.Context, runnerID string) { NotifyChanged(ctx, s.h, runnerID) }
func NotifyChanged(ctx context.Context, h *host.Host, runnerID string) {
	h.Events.Emit(host.Event{Type: "runner.changed", RunnerID: runnerID})
	h.Work.Notify()
	if h.Sockets != nil {
		_, _ = h.Sockets.Publish(ctx, "agents:runners", object{"kind": "runners.changed", "runnerId": runnerID})
	}
}

func Authenticate(ctx context.Context, h *host.Host, req *http.Request, expectedRunnerID string) (string, error) {
	runner, err := authenticate(ctx, h, req, expectedRunnerID, req.Method != http.MethodGet && req.Method != http.MethodHead)
	if err != nil {
		return "", err
	}
	if !runner.served() {
		return "", apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Reason: "PROTOCOL_UNSUPPORTED", Domain: "agents", Message: text(compatibility(runner.protocol)["message"]), Metadata: object{"protocolVersion": 18, "minProtocolVersion": 3}})
	}
	return runner.id, nil
}

// AuthenticateClaim returns whether the authenticated runner can claim work.
// The initial request touches the runner; a recheck after waiting only reads its current state.
func AuthenticateClaim(ctx context.Context, h *host.Host, req *http.Request, touch bool) (string, bool, error) {
	runner, err := authenticate(ctx, h, req, "", touch)
	return runner.id, err == nil && runner.served(), err
}

type runnerIdentity struct {
	id       string
	status   string
	protocol int
}

func (r runnerIdentity) served() bool {
	return r.status != "upgrade_required" && statusOf(r.protocol) == "online"
}

func authenticate(ctx context.Context, h *host.Host, req *http.Request, expected string, touch bool) (runnerIdentity, error) {
	var runnerID, credentialID string
	var revokedAt, status sql.NullString
	var lastSeen database.UTCDateTime
	var protocol sql.NullInt64
	var inactive bool
	err := h.DB.QueryRowContext(ctx, `SELECT c."runner_id",c."id",c."revoked_at",r."status",r."protocol_version",r."last_seen_at",CASE WHEN u."disabled_at" IS NOT NULL OR u."deleted_at" IS NOT NULL THEN TRUE ELSE FALSE END
 FROM "ag_runner_credentials" c LEFT JOIN "ag_runners" r ON r."id"=c."runner_id" LEFT JOIN "user" u ON u."id"=r."owner_user_id" WHERE c."key_hash"=?`, hash(req.Header.Get("x-nocobase-runner-key"))).Scan(&runnerID, &credentialID, &revokedAt, &status, &protocol, &lastSeen, &inactive)
	if errors.Is(err, sql.ErrNoRows) {
		return runnerIdentity{}, fail(apierror.Unauthenticated, "RUNNER_KEY_INVALID", "The runner key is not valid. Register the runner again.")
	}
	if err != nil {
		return runnerIdentity{}, err
	}
	if revokedAt.Valid || !status.Valid || status.String == "revoked" {
		return runnerIdentity{}, revoked()
	}
	if inactive {
		return runnerIdentity{}, fail(apierror.Unauthenticated, "RUNNER_OWNER_DISABLED", "This runner's owner can no longer sign in, so the runner cannot work until their account is enabled again.")
	}
	if expected != "" && expected != runnerID {
		return runnerIdentity{}, notFound()
	}
	identity := runnerIdentity{id: runnerID, status: status.String, protocol: int(protocol.Int64)}
	if !touch {
		return identity, nil
	}
	if header := strings.TrimSpace(req.Header.Get("x-nocobase-protocol")); header != "" {
		version, err := strconv.ParseInt(header, 10, 32)
		if err != nil {
			version = 0
		}
		identity.protocol = int(version)
		identity.status = statusOf(identity.protocol)
	} else if identity.status != "upgrade_required" {
		identity.status = statusOf(identity.protocol)
	}
	now := time.Now()
	changed := identity.status != status.String || identity.protocol != int(protocol.Int64)
	if changed {
		return identity, changeProtocol(ctx, h, identity, credentialID, database.UTCDateTime(timestamp(now)))
	}
	if string(lastSeen) < timestamp(now.Add(-30*time.Second)) {
		at := database.UTCDateTime(timestamp(now))
		updated, err := h.DB.ExecContext(ctx, `UPDATE "ag_runners" SET "last_seen_at"=? WHERE "id"=? AND "status"<>'revoked'`, at, runnerID)
		if err != nil {
			return runnerIdentity{}, err
		}
		if count, err := updated.RowsAffected(); err != nil {
			return runnerIdentity{}, err
		} else if count == 0 {
			// Simultaneous requests can report the same timestamp and state on MySQL.
			var current bool
			if err := h.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM "ag_runners" WHERE "id"=? AND "status"<>'revoked'`, runnerID).Scan(&current); err != nil {
				return runnerIdentity{}, err
			}
			if !current {
				return runnerIdentity{}, revoked()
			}
		}
		if _, err = h.DB.ExecContext(ctx, `UPDATE "ag_runner_credentials" SET "last_used_at"=? WHERE "id"=? AND "revoked_at" IS NULL`, at, credentialID); err != nil {
			return runnerIdentity{}, err
		}

	}
	return identity, nil
}

func RegistrationTokenUsable(ctx context.Context, h *host.Host, token string) (bool, error) {
	var found bool
	err := h.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM "ag_registration_tokens" WHERE "token_hash"=? AND "used_at" IS NULL AND "expires_at">?`, hash(token), database.UTCDateTime(nowText())).Scan(&found)
	return found, err
}

var nativeTools = []string{"claude", "codex", "opencode", "pi"}
var catalogTools = []string{"claude", "codex", "opencode", "pi", "antigravity", "dsh", "copilot", "cursor", "qwen", "kimi", "codebuddy", "qoder", "goose", "auggie", "droid", "kilo", "cline", "amp", "vibe", "command-code", "gemini", "trae"}
var productPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)
var variablePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
var runnerFeatures = []string{"diagnostics", "strictSession", "outputBlocks", "workspaceKey", "input", "steer", "attachments", "checkout", "directories", "secrets", "skills", "archives", "jobs.build", "mounts", "npm", "gitCredentials", "gitTools", "gitSsh", "npmCredentials"}

func selected(v any) []string {
	if v == nil {
		return nativeTools
	}
	if list, ok := v.([]string); ok {
		return list
	}
	result := []string{}
	entries := array(v)
	for _, name := range catalogTools {
		if slices.Contains(entries, any(name)) {
			result = append(result, name)
		}
	}
	return result
}

func reported(v any, enabled []string) []any {
	result := []any{}
	for _, entry := range array(v) {
		if slices.Contains(enabled, text(mapping(entry)["kind"])) {
			result = append(result, entry)
		}
	}
	return result
}

func syncReportedTools(ctx context.Context, tx *sql.Tx, entries []any) error {
	if len(entries) == 0 {
		return nil
	}
	tools := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		tools = append(tools, mapping(entry))
	}
	return roster.SyncRunner(ctx, tx, tools)
}

func KnownTool(name string) bool { return slices.Contains(catalogTools, name) }

func validTool(entry any) bool {
	tool := mapping(entry)
	if !KnownTool(text(tool["kind"])) {
		return false
	}
	if _, ok := tool["authenticated"].(bool); !ok {
		return false
	}
	for _, field := range []string{"version", "path"} {
		if value, present := tool[field]; present {
			if _, ok := value.(string); !ok {
				return false
			}
		}
	}
	if status, present := tool["status"]; present && !slices.Contains([]string{"checking", "notInstalled", "needsLogin", "ready", "failed"}, text(status)) {
		return false
	}
	return true
}

func knownEntries(value any, valid func(any) bool) []any {
	result := []any{}
	for _, entry := range array(value) {
		if valid(entry) {
			result = append(result, entry)
		}
	}
	return result
}

func validPolicy(value any) bool {
	policy := mapping(value)
	if policy == nil {
		return false
	}
	for _, key := range []string{"agents", "subjects", "repos"} {
		if raw, present := policy[key]; present {
			patterns, ok := raw.([]any)
			if !ok || len(patterns) > 200 {
				return false
			}
			for _, entry := range patterns {
				if v := text(entry); v == "" || len(v) > 500 {
					return false
				}
			}
		}
	}
	return true
}

func validateReport(body object, strict bool) error {
	if _, ok := body["version"].(string); !ok || len(text(body["version"])) > 64 {
		return invalid("A valid version is required.")
	}
	if !strict {
		body["features"] = knownEntries(body["features"], func(v any) bool { return slices.Contains(runnerFeatures, text(v)) })
		body["tools"] = knownEntries(body["tools"], validTool)
	}
	for _, field := range []string{"features", "tools"} {
		if _, ok := body[field].([]any); !ok {
			return invalid(field + " must be an array.")
		}
	}
	for _, feature := range array(body["features"]) {
		if !slices.Contains(runnerFeatures, text(feature)) {
			return invalid("Unknown runner feature.")
		}
	}
	for _, tool := range array(body["tools"]) {
		if !validTool(tool) {
			return invalid("Invalid reported coding tool.")
		}
	}
	if product, present := body["product"]; present && !productPattern.MatchString(text(product)) {
		return invalid("Invalid runner product.")
	}
	if policy, present := body["policy"]; present && !validPolicy(policy) {
		return invalid("Invalid runner policy.")
	}
	if raw, present := body["variables"]; present {
		names, ok := raw.([]any)
		if !ok || len(names) > 200 {
			return invalid("Invalid runner variables.")
		}
		for _, name := range names {
			if !variablePattern.MatchString(text(name)) {
				return invalid("Invalid runner variable name.")
			}
		}
	}
	return nil
}

func cleanFeatures(v any) []string {
	result := []string{}
	for _, entry := range array(v) {
		name := text(entry)
		if !slices.Contains(result, name) {
			result = append(result, name)
		}
	}
	return result
}

type changeTx interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func revokeRecord(ctx context.Context, tx changeTx, runnerID, now string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE "ag_runners" SET "status"='revoked',"updated_at"=? WHERE "id"=?`, database.UTCDateTime(now), runnerID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE "ag_runner_credentials" SET "revoked_at"=? WHERE "runner_id"=? AND "revoked_at" IS NULL`, database.UTCDateTime(now), runnerID)
	return err
}

func (s *service) register(w http.ResponseWriter, r *http.Request) error {
	body, err := input(w, r)
	if err != nil {
		return err
	}
	protocol, ok := integer(body["protocolVersion"])
	if !ok || text(body["registrationToken"]) == "" || text(body["name"]) == "" {
		return invalid("A registration token, name and protocol version are required.")
	}
	for field, limit := range map[string]int{"name": 200, "hostname": 255, "os": 64, "arch": 64} {
		if value, ok := body[field].(string); !ok || len(value) > limit {
			return invalid("Invalid " + field + ".")
		}
	}
	if err = validateReport(body, statusOf(protocol) == "online"); err != nil {
		return err
	}
	ctx := r.Context()
	now := nowText()
	runnerID, err := s.generateID()
	if err != nil {
		return err
	}
	key := credential("fgk_")
	tx, err := s.h.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var owner, tools, toolSlots sql.NullString
	var trust string
	var slots sql.NullInt64
	tokenHash := hash(text(body["registrationToken"]))
	claimed, err := tx.ExecContext(ctx, `UPDATE "ag_registration_tokens" SET "used_at"=?,"runner_id"=? WHERE "token_hash"=? AND "used_at" IS NULL AND "expires_at">?`, database.UTCDateTime(now), runnerID, tokenHash, database.UTCDateTime(now))
	if err != nil {
		return err
	}
	count, err := claimed.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return badToken()
	}
	if err = tx.QueryRowContext(ctx, `SELECT "created_by_id","trust","enabled_tools","slots","tool_slots" FROM "ag_registration_tokens" WHERE "token_hash"=?`, tokenHash).Scan(&owner, &trust, &tools, &slots, &toolSlots); err != nil {
		return err
	}
	previous := `SELECT "id" FROM "ag_runners" WHERE "name"=? AND "hostname"=? AND "status"<>'revoked'`
	args := []any{body["name"], body["hostname"]}
	if owner.Valid {
		previous += ` AND "owner_user_id"=?`
		args = append(args, owner.String)
	} else {
		previous += ` AND "owner_user_id" IS NULL`
	}
	rows, err := tx.QueryContext(ctx, previous, args...)
	if err != nil {
		return err
	}
	var prior []string
	for rows.Next() {
		var old string
		if err = rows.Scan(&old); err != nil {
			rows.Close()
			return err
		}
		prior = append(prior, old)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, old := range prior {
		if err = revokeRecord(ctx, tx, old, now); err != nil {
			return err
		}
	}
	slotCount := 3
	if slots.Valid {
		slotCount = int(slots.Int64)
	}
	choices := decoded(tools)
	toolCapacity := decoded(toolSlots)
	reportedTools := reported(body["tools"], selected(choices))
	_, err = tx.ExecContext(ctx, `INSERT INTO "ag_runners" ("id","name","hostname","os","arch","version","product","protocol_version","features","tools","enabled_tools","trust","owner_user_id","status","slots","tool_slots","accept_jobs","policy","variables","last_seen_at","created_at","updated_at") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, runnerID, body["name"], body["hostname"], body["os"], body["arch"], body["version"], body["product"], protocol, jsonValue(cleanFeatures(body["features"])), jsonValue(reportedTools), jsonValue(choices), trust, nullable(owner), statusOf(protocol), slotCount, jsonValue(toolCapacity), false, jsonValue(body["policy"]), jsonValue(body["variables"]), database.UTCDateTime(now), database.UTCDateTime(now), database.UTCDateTime(now))
	if err != nil {
		return err
	}
	credentialID, err := s.generateID()
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO "ag_runner_credentials" ("id","runner_id","key_hash","key_prefix","created_at") VALUES (?,?,?,?,?)`, credentialID, runnerID, hash(key), key[:12], database.UTCDateTime(now)); err != nil {
		return err
	}
	if err = syncReportedTools(ctx, tx, reportedTools); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	for _, old := range prior {
		s.changed(ctx, old)
	}
	s.changed(ctx, runnerID)
	result := object{"runnerId": runnerID, "runnerKey": key, "enabledTools": selected(choices), "heartbeatIntervalMs": 15000, "pollTimeoutMs": 25000, "leaseRenewMs": 15000, "serverTime": now, "slots": slotCount}
	if owner.Valid && !SupportsProtocol(protocol) && s.h.Events.Listening("notice") {
		body["id"], body["ownerUserId"] = runnerID, owner.String
		s.h.Events.Emit(upgradeNotice(s.h, body, protocol))
	}
	if toolCapacity != nil {
		result["toolSlots"] = toolCapacity
	}
	appName := s.h.Config.App.Name
	if appName == "" {
		appName = "nocobase"
	}
	result["app"] = object{"id": appName, "name": appName}
	return data(w, result)
}
