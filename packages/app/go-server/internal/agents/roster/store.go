package roster

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
)

type databaseQuery interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type scanner interface{ Scan(...any) error }

const definitionColumns = `"id","name","description","name_text","description_text","avatar","source","status","tool","model","model_entries","instructions","action_scope","actions","max_concurrent_runs","max_attempts","tool_policy","chat_roles","last_reported_at","revision","created_at","updated_at","archived_at","deleted_at"`
const liveDefinition = `("source"='runner' OR "deleted_at" IS NULL)`

var effortOptions = map[string][]string{
	"claude":   {"low", "medium", "high", "xhigh", "max"},
	"codex":    {"low", "medium", "high", "xhigh", "max", "ultra"},
	"opencode": {"minimal", "low", "medium", "high", "xhigh", "max"},
	"pi":       {"off", "minimal", "low", "medium", "high", "xhigh"},
}
var toolNames = map[string]string{
	"claude": "Claude Code", "codex": "Codex", "opencode": "OpenCode", "pi": "Pi", "antigravity": "Antigravity", "dsh": "DSH", "copilot": "Copilot", "cursor": "Cursor", "qwen": "Qwen Code", "kimi": "Kimi CLI", "codebuddy": "CodeBuddy", "qoder": "Qoder", "goose": "Goose", "auggie": "Auggie", "droid": "Droid", "kilo": "Kilo Code", "cline": "Cline", "amp": "Amp", "vibe": "Vibe", "command-code": "Command Code", "gemini": "Gemini CLI", "trae": "Trae",
}
var reasoning = []string{"provider-default", "none", "minimal", "low", "medium", "high", "xhigh"}

func str(value any) string { s, _ := value.(string); return s }
func cleanText(s string) any {
	if s = strings.TrimSpace(s); s != "" {
		return s
	}
	return nil
}
func nowText() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000Z") }
func nullable(s sql.NullString) any {
	if s.Valid {
		return s.String
	}
	return nil
}
func jsonValue(value any) string { encoded, _ := json.Marshal(value); return string(encoded) }

func object(raw []byte) map[string]any {
	var value map[string]any
	_ = json.Unmarshal(raw, &value)
	return value
}

func validateRoles(roles []string) error {
	if len(roles) > 100 {
		return input("chatRoles", "At most 100 role keys are allowed")
	}
	for _, role := range roles {
		if strings.TrimSpace(role) == "" || len(role) > 255 {
			return input("chatRoles", "Invalid permission set key")
		}
	}
	return nil
}
func jsonNullable(value any) any {
	if value == nil {
		return nil
	}
	return jsonValue(value)
}
func jsonRows(raw []byte) []map[string]any {
	result := []map[string]any{}
	_ = json.Unmarshal(raw, &result)
	return result
}
func cleanList(list []string) []string {
	cleaned := make([]string, 0, len(list))
	seen := map[string]bool{}
	for _, value := range list {
		if value = strings.TrimSpace(value); value != "" && !seen[value] {
			seen[value] = true
			cleaned = append(cleaned, value)
		}
	}
	return cleaned
}
func normalizeRoles(list []string) []string {
	cleaned := cleanList(list)
	slices.Sort(cleaned)
	return cleaned
}
func initialEffort(tool string) any {
	if slices.Contains(effortOptions[tool], "medium") {
		return "medium"
	}
	return nil
}

// RunnerAgentID returns the stable identifier of a coding tool and model.
func RunnerAgentID(tool, model string) string {
	hash := sha256.Sum256([]byte(tool + "\x00" + model))
	return fmt.Sprintf("runner-%s-%x", tool, hash[:10])
}
func ChatAgentID(service, model string) string {
	hash := sha256.Sum256([]byte(service + "\x00" + model))
	return fmt.Sprintf("chat-%x", hash[:12])
}
func problem(status apierror.Status, reason, message string, metadata map[string]any) error {
	return apierror.New(apierror.Options{Status: status, Reason: reason, Domain: "agents", Message: message, Metadata: metadata})
}
func input(field, message string) error {
	return apierror.InvalidInput([]apierror.InputIssue{{Path: []any{field}, Message: message}})
}
func missing() error {
	return problem(apierror.NotFoundStatus, "AGENT_NOT_FOUND", "Agent not found.", nil)
}

func i18n(raw []byte) any {
	var value map[string]any
	if json.Unmarshal(raw, &value) != nil || str(value["key"]) == "" || str(value["ns"]) == "" {
		return nil
	}
	return map[string]any{"key": value["key"], "ns": value["ns"]}
}

func readDefinition(row scanner) (map[string]any, error) {
	var id, name, status string
	var created, updated, reported database.UTCDateTime
	var sourceValue, scopeValue, description, avatar, tool, model, instructions, archived, deleted sql.NullString
	var nameText, descriptionText, storedEntries, actionsJSON, policy, rolesJSON []byte
	var concurrency, attempts, revision int
	err := row.Scan(&id, &name, &description, &nameText, &descriptionText, &avatar, &sourceValue, &status, &tool, &model, &storedEntries, &instructions, &scopeValue, &actionsJSON, &concurrency, &attempts, &policy, &rolesJSON, &reported, &revision, &created, &updated, &archived, &deleted)
	if err != nil {
		return nil, err
	}
	source, scope := sourceValue.String, scopeValue.String
	originalSource := source
	if source != "system" && source != "service" {
		source = "runner"
	}
	if (originalSource != "runner" && (deleted.Valid || archived.Valid)) || (status != "enabled" && status != "disabled") {
		status = "disabled"
	}
	if scope != "caller_business" {
		scope = "custom"
	}
	if _, exists := toolNames[tool.String]; !exists {
		tool = sql.NullString{}
	}
	var chat any
	stored := jsonRows(storedEntries)
	if source == "service" && len(stored) > 0 {
		first := stored[0]
		if str(first["modelService"]) != "" && str(first["model"]) != "" {
			chat = map[string]any{"modelService": first["modelService"], "model": first["model"], "effort": cleanText(str(first["effort"])), "webSearch": first["webSearch"] != false}
		}
	}
	entries := make([]map[string]any, 0, len(stored))
	for _, entry := range stored {
		if kind := str(entry["tool"]); toolNames[kind] != "" {
			entries = append(entries, map[string]any{"tool": kind, "model": cleanText(str(entry["model"])), "effort": cleanText(str(entry["effort"]))})
		}
	}
	if originalSource == "runner" && tool.Valid {
		effort := initialEffort(tool.String)
		for _, entry := range entries {
			if entry["tool"] == tool.String && entry["model"] == cleanText(model.String) {
				effort = entry["effort"]
				break
			}
		}
		entries = []map[string]any{{"tool": tool.String, "model": cleanText(model.String), "effort": effort}}
	}
	var actions, roles []string
	_ = json.Unmarshal(actionsJSON, &actions)
	_ = json.Unmarshal(rolesJSON, &roles)
	var roleValue, policyValue any
	if normalized := normalizeRoles(roles); len(normalized) > 0 {
		roleValue = normalized
	}
	if policy != nil {
		var decoded map[string]any
		_ = json.Unmarshal(policy, &decoded)
		if decoded == nil {
			decoded = map[string]any{}
		}
		policyValue = decoded
	}
	return map[string]any{"id": id, "name": name, "description": nullable(description), "nameText": i18n(nameText), "descriptionText": i18n(descriptionText), "avatar": nullable(avatar), "source": source, "status": status, "tool": nullable(tool), "model": nullable(model), "chat": chat, "modelEntries": entries, "instructions": nullable(instructions), "actionScope": scope, "actions": cleanList(actions), "maxConcurrentRuns": concurrency, "maxAttempts": attempts, "toolPolicy": policyValue, "chatRoles": roleValue, "lastReportedAt": cleanText(string(reported)), "revision": revision, "createdAt": string(created), "updatedAt": string(updated)}, nil
}

func entriesOf(agent map[string]any) []map[string]any {
	entries, _ := agent["modelEntries"].([]map[string]any)
	return entries
}

// Get returns a live definition, or nil when its identifier has no live agent.
func Get(ctx context.Context, db *sql.DB, id string) (map[string]any, error) { return get(ctx, db, id) }
func get(ctx context.Context, db databaseQuery, id string) (map[string]any, error) {
	value, err := readDefinition(db.QueryRowContext(ctx, `SELECT `+definitionColumns+` FROM "ag_agents" WHERE "id"=? AND `+liveDefinition, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return value, err
}
func required(ctx context.Context, db databaseQuery, id string) (map[string]any, error) {
	value, err := get(ctx, db, id)
	if err == nil && value == nil {
		return nil, missing()
	}
	return value, err
}

// List returns all live definitions in directory order.
func List(ctx context.Context, db *sql.DB) ([]map[string]any, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+definitionColumns+` FROM "ag_agents" WHERE `+liveDefinition+` ORDER BY "name","id"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []map[string]any{}
	for rows.Next() {
		item, err := readDefinition(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

// MayInvoke checks whether a coding definition can accept work from a person.
func MayInvoke(agent map[string]any, _ string) bool {
	return agent["status"] == "enabled" && len(entriesOf(agent)) > 0
}

// MayChat evaluates the agent's audience against the person's effective permission sets.
func MayChat(agent map[string]any, p *authorization.Permissions) bool {
	roles, _ := agent["chatRoles"].([]string)
	if len(roles) == 0 {
		return true
	}
	if p == nil {
		return false
	}
	if p.IsUnrestricted() {
		return true
	}
	for _, role := range p.PermissionSets() {
		if slices.Contains(roles, role) {
			return true
		}
	}
	return false
}

type modelService struct {
	name, title, provider string
	enabled, keySet       bool
	models                map[string]map[string]any
}

func serviceStatus(agent map[string]any, service *modelService) (unusable, problem any) {
	chat, _ := agent["chat"].(map[string]any)
	if chat != nil {
		switch {
		case service == nil:
			problem = "gone"
		case !service.enabled:
			problem = "off"
		case !service.keySet && service.provider != "ollama" && service.provider != "openai-compatible":
			problem = "noKey"
		}
	}
	switch {
	case agent["status"] == "disabled":
		unusable = "disabled"
	case chat == nil:
		unusable = "notConfigured"
	case problem != nil:
		unusable = "serviceUnavailable"
	case service.models[str(chat["model"])]["kind"] != "chat":
		unusable = "modelUnavailable"
	}
	return unusable, problem
}

func getModelService(ctx context.Context, db databaseQuery, name string) (*modelService, error) {
	var item modelService
	var raw []byte
	err := db.QueryRowContext(ctx, `SELECT "name","title","provider","enabled",CASE WHEN LENGTH("api_key_encrypted")>0 THEN 1 ELSE 0 END,"models" FROM "ag_model_services" WHERE "name"=?`, name).Scan(&item.name, &item.title, &item.provider, &item.enabled, &item.keySet, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	item.models = map[string]map[string]any{}
	for _, model := range jsonRows(raw) {
		item.models[str(model["value"])] = model
	}
	return &item, nil
}

var runnerModelLabels = map[string]string{
	"claude-opus-4-6": "Opus 4.6", "claude-sonnet-4-6": "Sonnet 4.6", "claude-opus-5-5": "Opus 5.5",
	"claude-sonnet-5": "Sonnet 5", "claude-haiku-4-5": "Haiku 4.5", "claude-fable-5-1": "Fable 5.1",
	"gpt-5.5": "GPT-5.5", "gpt-4": "GPT-4", "gpt-4o": "GPT-4o", "gpt-4o-2024-05-13": "GPT-4o (2024-05-13)",
	"o1": "o1", "gpt-6.1-sol": "GPT-6.1 Sol", "gpt-6-sol": "GPT-6 Sol", "gpt-6-astra": "GPT-6 Astra", "gpt-6-luna": "GPT-6 Luna",
}

var modelAcronyms = []string{"ai", "api", "glm", "gpt", "llm", "oss", "r1", "vl"}
var modelBrands = map[string]string{
	"chatglm": "ChatGLM", "deepseek": "DeepSeek", "gemini": "Gemini", "gemma": "Gemma", "kimi": "Kimi",
	"llama": "Llama", "minimax": "MiniMax", "mistral": "Mistral", "qwen": "Qwen", "qwq": "QwQ",
}
var modelBrandPrefix = regexp.MustCompile(`^[a-z]+`)
var modelParameterCount = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?[bkmt]$`)

func modelWord(word, lower string) string {
	if slices.Contains(modelAcronyms, lower) || modelParameterCount.MatchString(lower) {
		return strings.ToUpper(lower)
	}
	if word == lower {
		prefix := modelBrandPrefix.FindString(lower)
		if brand := modelBrands[prefix]; brand != "" {
			return brand + word[len(prefix):]
		}
	}
	if len(word) > 1 && word[0] == 'o' && startsDigit(word[1:]) {
		return word
	}
	first, size := utf8.DecodeRuneInString(word)
	return string(unicode.ToUpper(first)) + word[size:]
}

func startsDigit(word string) bool {
	return word != "" && word[0] >= '0' && word[0] <= '9'
}

func digitsOnly(word string) bool {
	return strings.Trim(word, "0123456789") == ""
}

func readableModelName(tool, model string) string {
	short := model[strings.LastIndexByte(model, '/')+1:]
	words := strings.FieldsFunc(short, func(r rune) bool { return r == '-' || r == '_' })
	if len(words) > 1 && strings.EqualFold(words[0], tool) && !startsDigit(words[1]) {
		words = words[1:]
	}
	if len(words) == 0 {
		return model
	}
	var name strings.Builder
	var previous string
	for _, word := range words {
		lower := strings.ToLower(word)
		if previous != "" {
			switch {
			case digitsOnly(word) && digitsOnly(previous):
				name.WriteByte('.')
			case slices.Contains(modelAcronyms, previous) && (startsDigit(word) || slices.Contains(modelAcronyms, lower)):
				name.WriteByte('-')
			default:
				name.WriteByte(' ')
			}
		}
		name.WriteString(modelWord(word, lower))
		previous = lower
	}
	return name.String()
}

func sanitizeAgentName(value string) string {
	value = strings.Map(func(r rune) rune {
		switch {
		case r == '[':
			return '('
		case r == ']':
			return ')'
		case r < ' ' || r == '\x7f':
			return ' '
		default:
			return r
		}
	}, value)
	return strings.Join(strings.Fields(value), " ")
}

func ToolDisplayName(tool string) string { return toolNames[tool] }

func ModelLabel(tool, model string) string {
	normalized := normalizedModel(tool, model)
	modelLabel := ""
	if effortOptions[tool] != nil {
		lookup := normalized
		if tool == "opencode" || tool == "pi" {
			if provider, rest, ok := strings.Cut(lookup, "/"); ok && provider != "" {
				lookup = rest
			}
		}
		modelLabel = runnerModelLabels[strings.ToLower(lookup)]
	}
	if modelLabel == "" {
		modelLabel = readableModelName(tool, normalized)
	}
	return modelLabel
}

func runnerName(tool, model, display string) string {
	label := toolNames[tool]
	if model == "" {
		return label
	}
	if tool == "claude" {
		label = "Claude"
	}
	modelLabel := display
	if display == "" || display == model || tool == "opencode" || tool == "pi" {
		modelLabel = ModelLabel(tool, model)
	}
	modelLabel = sanitizeAgentName(modelLabel)
	if modelLabel == "" {
		modelLabel = model
	}
	return label + " · " + modelLabel
}

var modelReleaseSuffix = regexp.MustCompile(`-(?:[0-9]{8}|latest)$`)

func normalizedModel(tool, model string) string {
	if effortOptions[tool] == nil {
		return model
	}
	model = strings.TrimSpace(model)
	prefix := ""
	if tool == "opencode" || tool == "pi" {
		if index := strings.IndexByte(model, '/'); index > 0 {
			prefix, model = model[:index+1], model[index+1:]
		}
	}
	model = modelReleaseSuffix.ReplaceAllString(model, "")
	switch strings.ToLower(model) {
	case "opus":
		model = "claude-opus-5-5"
	case "sonnet":
		model = "claude-sonnet-5"
	case "haiku":
		model = "claude-haiku-4-5"
	}
	return prefix + model
}

// RunnerEffort resolves a subject override against the selected model's reported capabilities.
func RunnerEffort(reports []any, tool, model, effort string) (any, error) {
	if effort == "" || model == "" {
		return nil, nil
	}
	id := normalizedModel(tool, model)
	for _, v := range reports {
		report, _ := v.(map[string]any)
		if report["kind"] != tool {
			continue
		}
		models, _ := report["models"].([]any)
		for _, v := range models {
			item, _ := v.(map[string]any)
			if normalizedModel(tool, str(item["id"])) != id {
				continue
			}
			options, known := item["efforts"].([]any)
			if !known && len(effortOptions[tool]) != 0 {
				return nil, nil
			}
			if slices.Contains(effortOptions[tool], effort) && slices.Contains(options, any(effort)) {
				return effort, nil
			}
			return nil, errors.New("the runtime does not support this reasoning effort for the selected model")
		}
		break
	}
	return nil, nil
}

func readyTool(report map[string]any, tool string) bool {
	status := str(report["status"])
	return report["kind"] == tool && report["authenticated"] == true && (status == "" || status == "ready")
}

// SyncRunner refreshes the definitions reported by an authenticated runner.
func SyncRunner(ctx context.Context, tx *sql.Tx, tools []map[string]any) error {
	now := time.Now().UTC()
	format := "2006-01-02T15:04:05.000Z"
	ids := map[string]bool{}
	for _, report := range tools {
		tool := str(report["kind"])
		if !readyTool(report, tool) {
			continue
		}
		models, _ := report["models"].([]any)
		if report["modelsDetectionStatus"] == "unsupported" && effortOptions[tool] == nil {
			models = []any{map[string]any{"id": ""}}
		}
		for _, entry := range models {
			model, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			name := normalizedModel(tool, str(model["id"]))
			id := RunnerAgentID(tool, name)
			if ids[id] {
				continue
			}
			ids[id] = true
			if _, err := tx.ExecContext(ctx, `UPDATE ag_agents SET last_reported_at=? WHERE id=? AND source='runner' AND (last_reported_at IS NULL OR last_reported_at<=?)`, database.UTCDateTime(now.Format(format)), id, database.UTCDateTime(now.Add(-10*time.Minute).Format(format))); err != nil {
				return err
			}
		}
	}
	return nil
}
func withdrawQueued(ctx context.Context, tx *sql.Tx, id, actor, now string) error {
	_, err := tx.ExecContext(ctx, `UPDATE ag_runs SET status='cancelled',cancel_requested_at=?,finished_at=?,updated_at=?,cancelled_by_id=?,failure_reason='cancelled',accepts_input=FALSE,revision=revision+1 WHERE agent_id=? AND status='queued'`, database.UTCDateTime(now), database.UTCDateTime(now), database.UTCDateTime(now), actor, id)
	return err
}
