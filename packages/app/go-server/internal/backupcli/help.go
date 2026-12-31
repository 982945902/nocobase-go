package backupcli

const topicHelp = `Create, verify, inspect and restore application backups.

USAGE
  $ nocobase backup COMMAND

COMMANDS
  backup capabilities  Report the installed backup and restore capabilities.
  backup create        Create a verified application backup.
  backup inspect       Show the contents of an application backup.
  backup restore       Restore an application backup while the application is
                       stopped.
  backup verify        Check backup integrity and application compatibility.
`

const globalHelp = `
GLOBAL FLAGS
  --json  Format output as json.
`

const fileHelp = `
ARGUMENTS
  FILE  Application backup archive.
`

type flagKind uint8

const (
	booleanFlag flagKind = iota + 1
	valueFlag
	multipleFlag
)

type commandSpec struct {
	file  bool
	flags map[string]flagKind
	help  string
}

var commands = map[string]commandSpec{
	"capabilities": {help: `Report the installed backup and restore capabilities.

USAGE
  $ nocobase backup capabilities [--json]
`},
	"create": {
		flags: map[string]flagKind{
			"output": valueFlag, "offline": booleanFlag, "files-only": booleanFlag,
			"include-connection": multipleFlag, "exclude-connection": multipleFlag,
			"include-disk": multipleFlag, "exclude-disk": multipleFlag,
		},
		help: `Create a verified application backup.

USAGE
  $ nocobase backup create --output <value> [--json] [--offline]
    [--files-only | --include-connection <value>... | --exclude-connection
    <value>...] [--include-disk <value>...] [--exclude-disk <value>...]

FLAGS
  --output=<value>                 (required) Path of the new tar.gz archive.
  --offline                        Require the application to be stopped before
                                   taking snapshots.
  --files-only                     Back up Drive disks without accessing
                                   databases.
  --include-connection=<value>...  Include only these database connections.
  --exclude-connection=<value>...  Exclude these database connections.
  --include-disk=<value>...        Include only these Drive disks.
  --exclude-disk=<value>...        Exclude these Drive disks.
`,
	},
	"inspect": {file: true, help: `Show the contents of an application backup.

USAGE
  $ nocobase backup inspect FILE [--json]
` + fileHelp},
	"restore": {
		file: true,
		flags: map[string]flagKind{
			"sha256": valueFlag, "connection": multipleFlag, "allow-partial": booleanFlag, "files-only": booleanFlag,
		},
		help: `Restore an application backup while the application is stopped.

USAGE
  $ nocobase backup restore FILE [--json] [--sha256 <value>] [--connection
    <value>...] [--allow-partial] [--files-only]
` + fileHelp + `
FLAGS
  --sha256=<value>         Expected SHA-256 of the complete archive.
  --connection=<value>...  Restore only these database connections.
  --allow-partial          Permit restoring only the selected database
                           connections.
  --files-only             Restore only local files. Full archives still require
                           database compatibility checks.
`,
	},
	"verify": {
		file:  true,
		flags: map[string]flagKind{"sha256": valueFlag, "files-only": booleanFlag, "archive-only": booleanFlag},
		help: `Check backup integrity and application compatibility.

USAGE
  $ nocobase backup verify FILE [--json] [--sha256 <value>] [--files-only |
    --archive-only]
` + fileHelp + `
FLAGS
  --sha256=<value>  Expected SHA-256 of the complete archive.
  --files-only      Verify a files-only backup against the application without
                    accessing databases.
  --archive-only    Check the archive without comparing it with this
                    application.
`,
	},
}
