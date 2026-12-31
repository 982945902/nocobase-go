package appcli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"nocobase.local/server/internal/collectioncli"
	"nocobase.local/server/internal/migration"
)

type sampleFailure struct {
	Name  string `json:"name"`
	Error string `json:"error"`
}

type sampleResult struct {
	Executed []string        `json:"executed"`
	Failed   []sampleFailure `json:"failed"`
}

type commandResult struct {
	SampleData       *sampleResult                 `json:"sampleData,omitempty"`
	Collections      []collectioncli.RefreshResult `json:"collections,omitempty"`
	DryRun           bool                          `json:"dryRun,omitempty"`
	Plan             *[]planEntry                  `json:"plan,omitempty"`
	Results          []taskResult                  `json:"results"`
	ResetConnections []string                      `json:"resetConnections,omitempty"`
}

type planEntry struct {
	Connection string   `json:"connection"`
	Kind       string   `json:"kind"`
	Action     string   `json:"action"`
	Reason     string   `json:"reason,omitempty"`
	Tasks      []string `json:"tasks"`
	Batch      *int     `json:"batch,omitempty"`
}

type taskResult struct {
	Connection     string                    `json:"connection"`
	Kind           string                    `json:"kind"`
	Status         string                    `json:"status"`
	Reason         string                    `json:"reason,omitempty"`
	Error          string                    `json:"error,omitempty"`
	Batch          *int                      `json:"batch,omitempty"`
	Executed       *[]string                 `json:"executed,omitempty"`
	Skipped        *[]string                 `json:"skipped,omitempty"`
	SkippedSamples *[]string                 `json:"skippedSamples,omitempty"`
	RolledBack     *[]string                 `json:"rolledBack,omitempty"`
	Records        []migration.HistoryRecord `json:"records,omitempty"`
	Warnings       []migration.Warning       `json:"warnings,omitempty"`
	Pending        *[]string                 `json:"pending,omitempty"`
	DryRun         bool                      `json:"dryRun,omitempty"`
	Fresh          bool                      `json:"fresh,omitempty"`
	Repaired       *[]checksumChange         `json:"repaired,omitempty"`
	Lock           *migration.LockState      `json:"lock,omitempty"`
	Released       *bool                     `json:"released,omitempty"`
	LockReason     string                    `json:"lockReason,omitempty"`
}

type checksumChange struct {
	PackageName      string `json:"packageName"`
	Name             string `json:"name"`
	RecordedChecksum string `json:"recordedChecksum"`
	SourceChecksum   string `json:"sourceChecksum"`
}

type envelope struct {
	SchemaVersion int            `json:"schemaVersion"`
	OK            bool           `json:"ok"`
	Command       string         `json:"command"`
	Status        string         `json:"status"`
	Result        *commandResult `json:"result,omitempty"`
	Error         *commandError  `json:"error,omitempty"`
	Warnings      []string       `json:"warnings"`
}

type commandError struct {
	Code        string         `json:"code"`
	Message     string         `json:"message"`
	Suggestions []string       `json:"suggestions"`
	Details     *commandResult `json:"details,omitempty"`
}

func (r *commandResult) buildPlan(action string) {
	plan := make([]planEntry, 0, len(r.Results))
	for _, task := range r.Results {
		entry := planEntry{Connection: task.Connection, Kind: task.Kind, Action: action, Tasks: []string{}}
		switch {
		case task.Status == "skipped":
			entry.Action, entry.Reason = "skip", task.Reason
		case action == "rollback":
			entry.Batch, entry.Tasks = task.Batch, taskNames(task.RolledBack)
		case action == "repair":
			if task.Repaired != nil {
				for _, repaired := range *task.Repaired {
					entry.Tasks = append(entry.Tasks, repaired.Name)
				}
			}
		default:
			if action == "reset" && task.Kind == "seeds" {
				entry.Action = "apply"
			}
			entry.Tasks = taskNames(task.Pending)
		}
		plan = append(plan, entry)
	}
	r.Plan = &plan
}

func taskNames(values *[]string) []string {
	if values != nil && *values != nil {
		return *values
	}
	return []string{}
}

func (o options) report(stdout, stderr io.Writer, result commandResult, exit int, code string, err error) (int, error) {
	warnings := []string{}
	if result.SampleData != nil {
		for _, failure := range result.SampleData.Failed {
			warnings = append(warnings, fmt.Sprintf("Sample data %q could not be built: %s", failure.Name, failure.Error))
		}
	}
	for _, refresh := range result.Collections {
		if refresh.Status == "failed" {
			warnings = append(warnings, fmt.Sprintf("Could not refresh the Collection cache of %q: %s. The migrations are applied; run \"nocobase collections generate --connection %s\" to rebuild it.", refresh.Connection, refresh.Error, refresh.Connection))
		}
	}
	if o.json {
		doc := envelope{SchemaVersion: 1, OK: err == nil, Command: "db " + o.command, Warnings: warnings}
		if err == nil {
			doc.Status = "success-noop"
			for _, item := range result.Results {
				if !item.DryRun && (item.Fresh || len(taskNames(item.Executed)) > 0 || len(taskNames(item.RolledBack)) > 0 || item.Repaired != nil && len(*item.Repaired) > 0 || item.Released != nil && *item.Released) {
					doc.Status = "success"
					break
				}
			}
			if result.SampleData != nil {
				if len(result.SampleData.Failed) != 0 {
					doc.Status = "partial-success"
				} else if len(result.SampleData.Executed) != 0 {
					doc.Status = "success"
				}
			}
			doc.Result = &result
		} else {
			doc.Status = "failure"
			doc.Error = &commandError{Code: code, Message: err.Error(), Suggestions: []string{}}
			if result.Plan != nil || len(result.Results) > 0 {
				doc.Error.Details = &result
			}
		}
		if writeErr := json.NewEncoder(stdout).Encode(doc); writeErr != nil {
			return 1, errors.Join(err, writeErr)
		}
		return exit, nil
	}

	var text strings.Builder
	if result.Plan != nil {
		for _, entry := range *result.Plan {
			if entry.Reason != "" {
				fmt.Fprintf(&text, "%s %s: %s (%s)\n", entry.Connection, entry.Kind, entry.Action, entry.Reason)
				continue
			}
			fmt.Fprintf(&text, "%s %s: %s %s\n", entry.Connection, entry.Kind, entry.Action, taskList(entry.Tasks))
		}
	} else {
		for _, item := range result.Results {
			fmt.Fprintf(&text, "%s %s: %s", item.Connection, item.Kind, item.Status)
			if item.Reason != "" {
				fmt.Fprintf(&text, " (%s)", item.Reason)
			}
			text.WriteByte('\n')
			if item.Status == "completed" || len(taskNames(item.Executed))+len(taskNames(item.RolledBack)) > 0 {
				switch {
				case item.RolledBack != nil:
					fmt.Fprintf(&text, "Rolled back: %s\n", taskList(taskNames(item.RolledBack)))
				case item.Released != nil && *item.Released:
					fmt.Fprintf(&text, "Released: %s\n", item.Lock.LockedBy)
				case item.LockReason == "active":
					fmt.Fprintf(&text, "Held: %s. Use --force to release the active lock.\n", item.Lock.LockedBy)
				case item.LockReason == "not-held":
					text.WriteString("Not held.\n")
				case item.Repaired != nil:
					for _, record := range *item.Repaired {
						fmt.Fprintf(&text, "Repaired: %s (%s)\n", record.Name, record.PackageName)
					}
				default:
					fmt.Fprintf(&text, "Executed: %s\n", taskList(taskNames(item.Executed)))
				}
			}
		}
	}
	if result.SampleData != nil {
		fmt.Fprintf(&text, "Sample data services: %s\n", taskList(result.SampleData.Executed))
	}
	for _, warning := range warnings {
		if _, writeErr := fmt.Fprintln(stderr, warning); writeErr != nil {
			return 1, errors.Join(err, writeErr)
		}
	}
	for _, refresh := range result.Collections {
		if refresh.Status == "failed" {
			continue
		}
		if written, deleted := len(*refresh.Written), len(*refresh.Deleted); written+deleted > 0 {
			fmt.Fprintf(&text, "[%s] collections: refreshed (%d written, %d deleted)\n", refresh.Connection, written, deleted)
		} else {
			fmt.Fprintf(&text, "[%s] collections: up to date\n", refresh.Connection)
		}
	}
	if text.Len() != 0 {
		if _, writeErr := io.WriteString(stdout, text.String()); writeErr != nil {
			return 1, errors.Join(err, writeErr)
		}
	}
	for _, item := range result.Results {
		for _, warning := range item.Warnings {
			if _, writeErr := fmt.Fprintf(stderr, "%s %s: %s (%s)\n", item.Connection, item.Kind, warning.Name, warning.Kind); writeErr != nil {
				return 1, errors.Join(err, writeErr)
			}
		}
	}
	return exit, err
}

func taskList(tasks []string) string {
	if len(tasks) == 0 {
		return "none"
	}
	return strings.Join(tasks, ", ")
}
