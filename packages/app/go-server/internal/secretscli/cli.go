// Package secretscli runs local secret inventory and rotation commands without starting the application.
package secretscli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/secrets"
)

const usage = "Usage: nocobase secrets <status|rotate> [flags]"

const configureKeys = "Set secrets.keys in the configuration file, or SECRETS_KEYS=1:<key> in the environment, with a key from: openssl rand -hex 32."

type options struct {
	rotate, dryRun, json bool
	batchSize            int
}

type suggestion struct {
	Message string `json:"message"`
}

type commandError struct {
	Code        string       `json:"code"`
	Message     string       `json:"message"`
	Suggestions []suggestion `json:"suggestions"`
	Details     any          `json:"details,omitempty"`
}

func (e *commandError) Error() string {
	text := e.Message
	for _, tip := range e.Suggestions {
		text += "\n  Try this: " + tip.Message
	}
	return text
}

func failure(code, message string, tips ...string) *commandError {
	e := &commandError{Code: code, Message: message, Suggestions: make([]suggestion, 0, len(tips))}
	for _, tip := range tips {
		e.Suggestions = append(e.Suggestions, suggestion{Message: tip})
	}
	return e
}

// Run executes a secrets command. args starts with its topic. The caller prints returned errors.
func Run(ctx context.Context, root string, args []string, stdout, _ io.Writer) (int, error) {
	if len(args) == 0 || args[0] != "secrets" {
		return 2, errors.New(usage)
	}
	if len(args) == 1 || args[1] == "--help" || args[1] == "-h" || args[1] == "help" {
		if len(args) == 3 && args[1] == "help" {
			return Run(ctx, root, []string{"secrets", args[2], "--help"}, stdout, nil)
		}
		return printHelp(stdout, usage)
	}
	command := args[1]
	if command != "status" && command != "rotate" {
		command = ""
	}
	opts := options{batchSize: 200, rotate: command == "rotate", json: strings.EqualFold(os.Getenv("NOCOBASE_CONTENT_TYPE"), "json")}
	for _, arg := range args[2:] {
		if arg == "--" {
			break
		}
		opts.json = opts.json || arg == "--json"
	}
	if command == "" {
		opts.json = opts.json || args[1] == "--json"
		return opts.report(stdout, "secrets", "", nil, 2, failure("INVALID_USAGE", "Unknown secrets command. "+usage))
	}
	help, parseErr := opts.parse(args[2:])
	if help {
		text := "Usage: nocobase secrets " + command + " [flags]\n\nFLAGS\n  --batch-size=<value>  [default: 200] Rows read at a time.\n  --json                Format output as JSON."
		if opts.rotate {
			text = "Usage: nocobase secrets rotate [flags]\n\nFLAGS\n  --batch-size=<value>  [default: 200] Rows read and rewritten at a time.\n  --dry-run             Count what would be resealed and write nothing.\n  --json                Format output as JSON."
		}
		return printHelp(stdout, text)
	}
	name := "secrets " + command
	if parseErr != nil {
		return opts.report(stdout, name, "", nil, 2, failure("INVALID_USAGE", parseErr.Error()+"\nSee more help with --help"))
	}
	log := stdout
	if opts.json {
		log = io.Discard
	}
	result, outcome, err := opts.execute(ctx, root, log)
	var commandErr *commandError
	if err != nil && !errors.As(err, &commandErr) {
		return 1, err
	}
	exit := 0
	if commandErr != nil {
		exit = 1
	}
	return opts.report(stdout, name, outcome, result, exit, commandErr)
}

func (o *options) parse(args []string) (bool, error) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		flag, value, explicit := strings.Cut(arg, "=")
		switch flag {
		case "--help", "-h":
			return true, nil
		case "--json":
			if explicit {
				return false, errors.New("--json does not take a value")
			}
		case "--dry-run":
			if !o.rotate || explicit {
				return false, errors.New("Invalid --dry-run flag")
			}
			o.dryRun = true
		case "--batch-size":
			if !explicit && i+1 < len(args) && !strings.HasPrefix(args[i+1], "--") {
				i++
				value = args[i]
			}
			batch, err := strconv.Atoi(value)
			if err != nil || batch < 1 || uint64(batch) > 9007199254740991 {
				return false, errors.New("--batch-size must be an integer of at least 1")
			}
			o.batchSize = batch
		case "--":
			if !explicit && i+1 == len(args) {
				return false, nil
			}
			return false, errors.New("Unexpected argument")
		default:
			return false, errors.New("Unexpected argument or unknown flag")
		}
	}
	return false, nil
}

func printHelp(out io.Writer, text string) (int, error) {
	if _, err := fmt.Fprintln(out, text); err != nil {
		return 1, err
	}
	return 0, nil
}

func (o options) report(out io.Writer, command, status string, result any, exit int, commandErr *commandError) (int, error) {
	if !o.json {
		if commandErr != nil {
			return exit, commandErr
		}
		return exit, nil
	}
	if commandErr != nil {
		status, result = "failure", nil
	}
	doc := struct {
		SchemaVersion int           `json:"schemaVersion"`
		OK            bool          `json:"ok"`
		Command       string        `json:"command"`
		Status        string        `json:"status"`
		Result        any           `json:"result,omitempty"`
		Error         *commandError `json:"error,omitempty"`
		Warnings      []string      `json:"warnings"`
	}{1, commandErr == nil, command, status, result, commandErr, []string{}}
	encoder := json.NewEncoder(out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(doc); err != nil {
		return 1, err
	}
	return exit, nil
}

func (o options) execute(ctx context.Context, root string, log io.Writer) (any, string, error) {
	cfg, err := config.Load(config.Options{Root: root})
	if err != nil {
		return nil, "", failure("UNEXPECTED", "Could not load the application configuration.")
	}
	if len(cfg.SecretKeys) == 0 {
		return nil, "", failure("SECRETS_NOT_CONFIGURED", "No secrets key is configured. Run pnpm nocobase config init, or set secrets.keys in the configuration file (SECRETS_KEYS in the environment) to a random key such as one from: openssl rand -hex 32.", configureKeys)
	}
	if _, err = secrets.New(cfg.SecretKeys, "check"); err != nil {
		return nil, "", failure("SECRETS_NOT_CONFIGURED", "The secrets keys are invalid.", configureKeys)
	}
	current := cfg.SecretKeys[0].Version
	stores := registeredStores(cfg)
	var db *database.Manager
	if len(stores) != 0 {
		if cfg.Database.Dialect != "postgres" && cfg.Database.Dialect != "postgresql" {
			return nil, "", failure("UNEXPECTED", "The secrets command requires a PostgreSQL default connection.")
		}
		db, err = database.NewManager(cfg.Database, cfg.Paths.Storage)
		if err != nil {
			return nil, "", failure("UNEXPECTED", "Could not configure the default database connection.")
		}
		defer db.Close()
	}
	if o.rotate {
		return o.rotateStores(ctx, db, stores, cfg.SecretKeys, current, log)
	}
	return o.statusStores(ctx, db, stores, current, log)
}
