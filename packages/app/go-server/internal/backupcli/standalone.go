package backupcli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"nocobase.local/server/internal/backup"
	"nocobase.local/server/internal/config"
)

const usage = `app-backup create --output FILE [--offline] [--files-only]
app-backup inspect FILE [--sha256 DIGEST]
app-backup verify FILE [--sha256 DIGEST] [--archive-only | --files-only]
app-backup restore FILE [--sha256 DIGEST] [--files-only | --connection NAME --allow-partial]
app-backup capabilities

Run COMMAND --help for command flags.`

type names []string

func (n *names) String() string { return strings.Join(*n, ",") }
func (n *names) Set(value string) error {
	if value == "" {
		return errors.New("a name is required")
	}
	*n = append(*n, value)
	return nil
}

// RunStandalone runs the app-backup executable's command line.
func RunStandalone(ctx context.Context, args []string, out, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		fmt.Fprintln(out, usage)
		return 0
	}
	command, args := args[0], args[1:]
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(stderr)
	var cfgOptions config.Options
	var jsonMode, archiveOnly, filesOnly, tenant, offline, partial bool
	var selection, inDatabase, outDatabase, inDisk, outDisk names
	var output, sha, tmp string
	flags.BoolVar(&jsonMode, "json", false, "Print structured JSON.")
	if command != "inspect" && command != "capabilities" {
		flags.StringVar(&cfgOptions.Root, "root", "", "Application deployment directory.")
		flags.StringVar(&cfgOptions.CodeDir, "code-dir", "", "Application code directory.")
		flags.StringVar(&cfgOptions.StorageDir, "storage-dir", "", "Application storage directory.")
		flags.StringVar(&cfgOptions.ConfigPath, "config", "", "Application configuration file.")
		flags.BoolVar(&tenant, "tenant", os.Getenv("NOCOBASE_TENANT_ID") != "", "Limit PostgreSQL capture or restore to the tenant schema.")
	}
	if command != "capabilities" {
		flags.StringVar(&tmp, "tmp-dir", "", "Temporary workspace parent.")
	}
	switch command {
	case "create":
		flags.StringVar(&output, "output", "", "Path of the new backup archive.")
		flags.BoolVar(&offline, "offline", false, "Require the application to be stopped.")
		flags.BoolVar(&filesOnly, "files-only", false, "Capture Drive files without backing up databases.")
		flags.Var(&inDatabase, "include-connection", "Include a named database connection. May be repeated.")
		flags.Var(&outDatabase, "exclude-connection", "Exclude a named database connection. May be repeated.")
		flags.Var(&inDisk, "include-disk", "Include a named Drive disk. May be repeated.")
		flags.Var(&outDisk, "exclude-disk", "Exclude a named Drive disk. May be repeated.")
	case "inspect":
	case "verify":
		flags.BoolVar(&archiveOnly, "archive-only", false, "Verify the archive without a configured application.")
		flags.BoolVar(&filesOnly, "files-only", false, "Verify a files-only archive against the application.")
	case "restore":
		flags.BoolVar(&filesOnly, "files-only", false, "Restore Drive files only.")
		flags.Var(&selection, "connection", "Restore a named database connection. May be repeated.")
		flags.BoolVar(&partial, "allow-partial", false, "Permit a restore of only the selected databases.")
	case "capabilities":
	default:
		fmt.Fprintln(stderr, usage)
		return 2
	}
	positional := command == "inspect" || command == "verify" || command == "restore"
	if positional {
		flags.StringVar(&sha, "sha256", "", "Expected SHA-256 digest of the entire archive.")
	}
	var file string
	if positional && len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		file, args = args[0], args[1:]
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if positional && file == "" && flags.NArg() == 1 {
		file = flags.Arg(0)
	} else if flags.NArg() > 0 {
		fmt.Fprintln(stderr, "Unexpected positional arguments.")
		return 2
	}
	if positional && file == "" || command == "create" && output == "" || archiveOnly && filesOnly {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	op := operation{
		command: command, file: file, config: cfgOptions, archiveOnly: archiveOnly, filesOnly: filesOnly,
		create:  backup.CreateOptions{Output: output, TmpDir: tmp, Offline: offline, FilesOnly: filesOnly, IncludeConnections: inDatabase, ExcludeConnections: outDatabase, IncludeDisks: inDisk, ExcludeDisks: outDisk},
		verify:  backup.VerifyOptions{SHA256: sha, TmpDir: tmp},
		restore: backup.RestoreOptions{Connections: selection, AllowPartial: partial, FilesOnly: filesOnly, SHA256: sha, TmpDir: tmp},
	}
	result, err := op.run(ctx, &tenant)
	switch v := result.(type) {
	case backup.VerifyResult:
		if err == nil && !v.OK && len(v.Problems) > 0 {
			err = v.Problems[0]
		}
	case capabilities:
		result = map[string]schemaCapability{"postgres": v.Postgres, "kingbase": v.Kingbase}
	}
	return reportStandalone(out, stderr, jsonMode, result, err)
}

func reportStandalone(out, stderr io.Writer, jsonMode bool, result any, err error) int {
	if err != nil {
		issue := backupError(err)
		if jsonMode {
			_ = json.NewEncoder(out).Encode(map[string]any{"ok": false, "error": issue})
		} else {
			fmt.Fprintf(stderr, "%s: %s\n", issue.Code, issue.Message)
		}
		return 1
	}
	if !jsonMode {
		switch v := result.(type) {
		case backup.CreateResult:
			fmt.Fprintf(out, "Created %s (%d bytes, SHA-256 %s).\n", v.File, v.Size, v.SHA256)
			return 0
		case backup.VerifyResult:
			fmt.Fprintf(out, "Verified backup (SHA-256 %s).\n", v.SHA256)
			return 0
		case backup.RestoreResult:
			for _, c := range v.Connections {
				fmt.Fprintf(out, "Database %s: %s.\n", c.Name, c.Status)
			}
			for _, d := range v.Disks {
				fmt.Fprintf(out, "Disk %s: %s.\n", d.Name, d.Status)
			}
			for _, f := range v.MissingFiles {
				fmt.Fprintf(stderr, "Referenced file is missing: %s/%s\n", f.Disk, f.Key)
			}
			return 0
		}
	}
	encoder := json.NewEncoder(out)
	if !jsonMode {
		encoder.SetIndent("", "  ")
	}
	if err := encoder.Encode(result); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}
