package approvals

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/moe"
)

type checkCommandError struct {
	Code        string `json:"code"`
	Message     string `json:"message"`
	Suggestions []any  `json:"suggestions"`
	Details     any    `json:"details,omitempty"`
}

func (e *checkCommandError) Error() string { return e.Message }

func approvalCheckFailure(code, message string, details any) *checkCommandError {
	return &checkCommandError{Code: code, Message: message, Suggestions: []any{}, Details: details}
}

type checkCommandOptions struct {
	directory, environment           string
	version                          int
	offline, explicitEnv, json, help bool
}

type checkEntry struct {
	Key       string   `json:"key"`
	Directory string   `json:"directory"`
	Problems  []object `json:"problems"`
}

type checkResult struct {
	Approvals []checkEntry `json:"approvals"`
	Errors    int          `json:"errors"`
	Warnings  int          `json:"warnings"`
}

// RunCheckCommand runs approval preflight without starting the application or importing a package.
func RunCheckCommand(ctx context.Context, root string, args []string, stdout, stderr io.Writer) (int, error) {
	opts := checkCommandOptions{json: strings.EqualFold(os.Getenv("NOCOBASE_CONTENT_TYPE"), "json")}
	for _, arg := range args {
		if arg == "--" {
			break
		}
		opts.json = opts.json || arg == "--json"
		opts.help = opts.help || arg == "--help" || arg == "-h"
	}
	if opts.help {
		_, err := fmt.Fprintln(stdout, "Usage: nocobase approvals check [dir] [--offline] [--env name] [--version number] [--json]\n\nChecks approval packages without importing them.")
		return 0, err
	}
	if failure := opts.parse(args); failure != nil {
		return opts.report(stdout, stderr, checkResult{}, failure, 2)
	}
	result, failure, exit := opts.run(ctx, root)
	return opts.report(stdout, stderr, result, failure, exit)
}

func (o *checkCommandOptions) parse(args []string) *checkCommandError {
	invalid := func(message, subject string) *checkCommandError {
		failure := approvalCheckFailure("INVALID_USAGE", message, nil)
		if subject != "" {
			failure.Suggestions = []any{object{"message": "See the command's " + subject + ":", "run": object{"command": "nocobase", "args": []string{"approvals", "check", "--help"}}}}
		}
		return failure
	}
	positional, hasDirectory := false, false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !positional && arg == "--" {
			positional = true
			continue
		}
		if positional || !strings.HasPrefix(arg, "-") {
			if hasDirectory {
				return invalid("Too many arguments; this command takes <dir>.", "arguments")
			}
			hasDirectory, o.directory = true, arg
			continue
		}
		flag, value, inline := strings.Cut(arg, "=")
		switch flag {
		case "--json", "--offline":
			if inline {
				return invalid("The flag "+flag+" does not take a value.", "flags")
			}
			o.offline = o.offline || flag == "--offline"
		case "--env", "--version":
			if !inline {
				i++
				if i == len(args) || strings.HasPrefix(args[i], "--") {
					return invalid("Missing value for "+flag+".", "flags")
				}
				value = args[i]
			}
			if flag == "--env" {
				o.explicitEnv, o.environment = true, value
			} else {
				parsed, err := strconv.Atoi(value)
				if err != nil || parsed < 1 {
					return invalid("Invalid value for --version.", "flags")
				}
				o.version = parsed
			}
		default:
			return invalid("Unknown flag "+flag+".", "flags")
		}
	}
	if o.version != 0 && o.offline {
		return invalid("--offline cannot be combined with --version.", "flags")
	}
	if o.version != 0 && o.explicitEnv {
		return invalid("--env cannot be combined with --version.", "flags")
	}
	if o.offline && !hasDirectory {
		return invalid("--offline needs the directory to check.", "")
	}
	if hasDirectory && o.directory == "" {
		o.directory = "."
	}
	return nil
}

func (o checkCommandOptions) report(stdout, stderr io.Writer, result checkResult, failure *checkCommandError, exit int) (int, error) {
	if o.json {
		doc := object{"schemaVersion": 1, "command": "approvals check", "ok": failure == nil, "status": "success", "warnings": []any{}}
		if failure == nil {
			doc["result"] = result
		} else {
			doc["status"], doc["error"] = "failure", failure
		}
		encoder := json.NewEncoder(stdout)
		encoder.SetEscapeHTML(false)
		return exit, encoder.Encode(doc)
	}
	var output strings.Builder
	for _, entry := range result.Approvals {
		if len(entry.Problems) == 0 {
			fmt.Fprintf(&output, "%s: no problems\n", entry.Key)
			continue
		}
		fmt.Fprintf(&output, "%s: %d problem(s)\n", entry.Key, len(entry.Problems))
		for _, problem := range entry.Problems {
			fmt.Fprintf(&output, "  %s/%s", entry.Key, problem["file"])
			for _, member := range []string{"line", "column"} {
				if value, ok := problem[member]; ok {
					fmt.Fprintf(&output, ":%v", value)
				}
			}
			fmt.Fprintf(&output, "  %s", problem["level"])
			if check, ok := problem["check"]; ok {
				fmt.Fprintf(&output, " #%v", check)
			}
			fmt.Fprintf(&output, " %s: %s", problem["code"], problem["message"])
			if path := asString(problem["path"]); path != "" {
				fmt.Fprintf(&output, " (%s)", path)
			}
			output.WriteByte('\n')
		}
	}
	if failure == nil && len(result.Approvals) == 0 {
		output.WriteString("No approvals found.\n")
	}
	if output.Len() != 0 {
		if _, err := io.WriteString(stdout, output.String()); err != nil {
			return 1, err
		}
	}
	if failure != nil {
		_, err := fmt.Fprintf(stderr, " ›   Error: %s\n ›   Code: %s\n", failure.Message, failure.Code)
		return exit, err
	}
	return exit, nil
}

func (o checkCommandOptions) run(ctx context.Context, root string) (checkResult, *checkCommandError, int) {
	fail := func(code, message string, details any, exit int) (checkResult, *checkCommandError, int) {
		return checkResult{}, approvalCheckFailure(code, message, details), exit
	}
	cfg, err := config.Load(config.Options{Root: root})
	if err != nil && !o.offline {
		return fail("COMMAND_FAILED", err.Error(), nil, 1)
	}
	checker := packageChecker{locale: asString(cfg.Setting("i18n.defaultLocale").Value), env: "env.json"}
	service := &service{}
	if !o.explicitEnv && !o.offline {
		o.environment = asString(cfg.Setting("approvals.env.file").Value)
	}
	if o.environment != "" || o.explicitEnv {
		checker.env = "env." + o.environment + ".json"
	}
	if o.directory == "" {
		o.directory = approvalDirectory(cfg)
	}
	directory, err := filepath.Abs(o.directory)
	if err != nil {
		return fail("COMMAND_FAILED", err.Error(), nil, 1)
	}
	directories := approvalCheckDirectories(directory)
	if o.version != 0 && (len(directories) != 1 || directories[0] != directory) {
		return fail("INVALID_USAGE", "--version needs one approval directory.", nil, 2)
	}
	if len(directories) != 0 {
		compiler := moe.Compiler{}
		checker.expression, err = compiler.Compile("expressions.ts", expressionSource+checkExpressionExport, "approvalCheckExpression")
		if err != nil {
			return fail("COMMAND_FAILED", err.Error(), nil, 1)
		}
	}
	var conn migration.Conn
	if !o.offline {
		manager, err := database.NewManager(cfg.Database, cfg.Paths.Storage)
		if err != nil {
			return fail("COMMAND_FAILED", "Invalid database connection configuration.", nil, 1)
		}
		defer manager.Close()
		db, err := manager.Open(ctx, cfg.Database.Name)
		if err != nil {
			return fail("COMMAND_FAILED", "Could not open the database connection.", nil, 1)
		}
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return fail("COMMAND_FAILED", "Could not begin approval validation.", nil, 1)
		}
		defer tx.Rollback()
		conn = approvalRuntimeConn(tx, false)
		if err := checker.loadApplication(ctx, conn); err != nil {
			return fail("COMMAND_FAILED", err.Error(), nil, 1)
		}
	}
	result := checkResult{Approvals: []checkEntry{}}
	for _, dir := range directories {
		files, err := readApprovalCheckFiles(dir)
		if err != nil {
			return fail("COMMAND_FAILED", err.Error(), nil, 1)
		}
		key := filepath.Base(dir)
		problems := checker.check(ctx, service, key, files)
		if conn != nil && !o.explicitEnv {
			stored, failure := checkedVersionEnv(ctx, conn, key, o.version)
			if failure != nil {
				return checkResult{}, failure, 1
			}
			if stored != nil {
				problems, err = checker.applyStoredPeople(ctx, conn, files, problems, stored)
				if err != nil {
					return fail("COMMAND_FAILED", err.Error(), nil, 1)
				}
			}
		}
		result.Approvals = append(result.Approvals, checkEntry{key, dir, problems})
		for _, p := range problems {
			if p["level"] == "error" {
				result.Errors++
			} else {
				result.Warnings++
			}
		}
	}
	if result.Errors != 0 {
		return result, approvalCheckFailure("APPROVALS_CHECK_FAILED", fmt.Sprintf("%d error(s) and %d warning(s) in the approvals.", result.Errors, result.Warnings), result), 1
	}
	return result, nil, 0
}

func approvalCheckDirectories(dir string) []string {
	isApproval := func(path string) bool {
		for _, name := range []string{"flow.json", "approval.json"} {
			if info, err := os.Stat(filepath.Join(path, name)); err == nil && info.Mode().IsRegular() {
				return true
			}
		}
		return false
	}
	if isApproval(dir) {
		return []string{dir}
	}
	entries, _ := os.ReadDir(dir)
	var found []string
	for _, entry := range entries {
		if entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") {
			child := filepath.Join(dir, entry.Name())
			if isApproval(child) {
				found = append(found, child)
			}
		}
	}
	return found
}

func checkedVersionEnv(ctx context.Context, db migration.Conn, key string, number int) (object, *checkCommandError) {
	var current sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT current_version_id FROM approval_flows WHERE key=?`, key).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		if number == 0 {
			return nil, nil
		}
		return nil, approvalCheckFailure("APPROVAL_FLOW_NOT_FOUND", fmt.Sprintf("There is no approval %q.", key), object{"key": key})
	}
	if err != nil {
		return nil, approvalCheckFailure("COMMAND_FAILED", "Could not read the approval flow.", nil)
	}
	query := `SELECT CAST(env AS text) FROM approval_flow_versions WHERE key=? ORDER BY no DESC LIMIT 1`
	args := []any{key}
	if number != 0 {
		query = `SELECT CAST(env AS text) FROM approval_flow_versions WHERE key=? AND no=?`
		args = append(args, number)
	} else if current.Valid {
		query = `SELECT CAST(env AS text) FROM approval_flow_versions WHERE key=? AND id=?`
		args = append(args, current.Int64)
	}
	var raw string
	err = db.QueryRowContext(ctx, query, args...).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		if number != 0 {
			return nil, approvalCheckFailure("VERSION_NOT_FOUND", fmt.Sprintf("Approval %q has no version %d.", key, number), object{"key": key, "versionNo": number})
		}
		return nil, approvalCheckFailure("VERSION_NOT_FOUND", "The approval version no longer exists.", object{"key": key})
	}
	env := object{}
	if err != nil || decodeStoredJSON(raw, &env) != nil {
		return nil, approvalCheckFailure("COMMAND_FAILED", "Could not read the approval version personnel.", nil)
	}
	if env == nil {
		env = object{}
	}
	return env, nil
}
