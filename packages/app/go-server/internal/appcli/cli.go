// Package appcli runs local application management commands.
package appcli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"nocobase.local/server/internal/migration"
)

const dbUsage = "Usage: nocobase db <apply|rollback|redo|reset|repair|unlock|seed|sample> [flags]"

type options struct {
	collections bool
	command     string
	connection  string
	all         bool
	dryRun      bool
	force       bool
	json        bool
}

// Run executes a local database command. args begins with "db". The caller
// supplies the resolved application root and owns printing returned errors.
// With --json, command failures are already printed and return a nonzero code
// with a nil error. Output failures are always returned to the caller.
func Run(ctx context.Context, root string, args []string, stdout, stderr io.Writer) (int, error) {
	if len(args) == 0 || args[0] != "db" {
		return 2, errors.New(dbUsage)
	}
	if len(args) == 1 || args[1] == "--help" || args[1] == "-h" || args[1] == "help" {
		if len(args) == 3 && args[1] == "help" {
			return Run(ctx, root, []string{"db", args[2], "--help"}, stdout, stderr)
		}
		return printLine(stdout, dbUsage)
	}
	opts := options{command: args[1]}
	flags := flag.NewFlagSet("db "+opts.command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var noCollections bool
	switch opts.command {
	case "rollback", "redo", "reset":
		flags.BoolVar(&opts.force, "force", false, "Allow destructive schema changes without interactive confirmation.")
		fallthrough
	case "apply":
		flags.BoolVar(&opts.dryRun, "dry-run", false, "Show the plan without changing the database.")
		flags.BoolVar(&opts.collections, "collections", true, "Refresh the Collection cache after schema changes in a source checkout.")
		flags.BoolVar(&noCollections, "no-collections", false, "Skip Collection cache generation.")
	case "repair":
		flags.BoolVar(&opts.force, "force", false, "Allow checksum repair without interactive confirmation.")
		flags.BoolVar(&opts.dryRun, "dry-run", false, "Show which checksums would be rewritten.")
	case "unlock":
		flags.BoolVar(&opts.force, "force", false, "Release a lock that is still sending heartbeats.")
	case "seed", "sample":
	default:
		return 2, fmt.Errorf("unknown database command %q. %s", opts.command, dbUsage)
	}
	flags.StringVar(&opts.connection, "connection", "", "Select a managed database connection by name.")
	flags.BoolVar(&opts.all, "all", false, "Select all managed database connections.")
	flags.BoolVar(&opts.json, "json", false, "Print the command result as JSON.")
	if err := flags.Parse(args[2:]); errors.Is(err, flag.ErrHelp) {
		if _, err := fmt.Fprintf(stdout, "Usage: nocobase db %s [flags]\n", opts.command); err != nil {
			return 1, err
		}
		var writeErr error
		flags.SetOutput(errorWriter{stdout, &writeErr})
		flags.PrintDefaults()
		if writeErr != nil {
			return 1, writeErr
		}
		return 0, nil
	} else if err != nil {
		return opts.report(stdout, stderr, commandResult{}, 2, "INVALID_USAGE", err)
	}
	var connectionPassed bool
	flags.Visit(func(f *flag.Flag) { connectionPassed = connectionPassed || f.Name == "connection" })
	var usageErr error
	switch {
	case flags.NArg() != 0:
		usageErr = fmt.Errorf("unexpected argument %q", flags.Arg(0))
	case connectionPassed && opts.connection == "":
		usageErr = errors.New("--connection requires a connection name")
	case opts.all && connectionPassed:
		usageErr = errors.New("--all and --connection are mutually exclusive")
	}
	if usageErr != nil {
		return opts.report(stdout, stderr, commandResult{}, 2, "INVALID_USAGE", usageErr)
	}

	opts.collections = opts.collections && !noCollections
	result, err := opts.execute(ctx, root)
	if err != nil {
		var forceErr forceRequired
		var devErr developmentOnly
		var locked *migration.LockBusyError
		switch {
		case errors.As(err, &forceErr):
			return opts.report(stdout, stderr, result, 2, "FORCE_REQUIRED", err)
		case errors.As(err, &devErr):
			return opts.report(stdout, stderr, result, 1, "DEVELOPMENT_ONLY", err)
		case errors.As(err, &locked):
			return opts.report(stdout, stderr, result, 1, "DATABASE_LOCKED", err)
		default:
			return opts.report(stdout, stderr, result, 1, "DATABASE_TASK_FAILED", err)
		}
	}
	return opts.report(stdout, stderr, result, 0, "", nil)
}

func printLine(w io.Writer, line string) (int, error) {
	if _, err := fmt.Fprintln(w, line); err != nil {
		return 1, err
	}
	return 0, nil
}

type errorWriter struct {
	io.Writer
	err *error
}

func (w errorWriter) Write(p []byte) (int, error) {
	if *w.err != nil {
		return 0, *w.err
	}
	n, err := w.Writer.Write(p)
	*w.err = err
	return n, err
}

func (o options) kinds() []string {
	switch o.command {
	case "apply", "reset", "repair", "unlock":
		return []string{"migrations", "seeds"}
	case "rollback", "redo":
		return []string{"migrations"}
	default:
		return []string{"seeds"}
	}
}
