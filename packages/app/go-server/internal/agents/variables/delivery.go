package variables

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"nocobase.local/server/internal/database"
)

type auditPosition struct {
	At string `json:"at"`
	ID string `json:"id"`
}

type auditEntry struct {
	ID       string   `json:"id"`
	At       string   `json:"at"`
	Action   string   `json:"action"`
	Names    []string `json:"names"`
	UserID   *string  `json:"userId"`
	UserName *string  `json:"userName"`
	RunID    *string  `json:"runId"`
	JobID    *string  `json:"jobId"`
	RunnerID *string  `json:"runnerId"`
}

func (s *Service) audit(ctx context.Context, conn Conn, target Target, action string, names []string, user, run, job, runner *string) error {
	data, err := json.Marshal(names)
	if err != nil {
		return err
	}
	id, err := s.generateID()
	if err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `INSERT INTO "ag_secret_audits" ("id", "scope", "scope_id", "action", "names", "user_id", "run_id", "job_id", "runner_id", "at") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, target.Scope, target.ScopeID, action, string(data), user, run, job, runner, s.now())
	return err
}

func (s *Service) audits(ctx context.Context, target Target, limit int, position *auditPosition) ([]auditEntry, error) {
	query := `SELECT entry."id", entry."at", entry."action", entry."names", entry."user_id", person."name", entry."run_id", entry."job_id", entry."runner_id"
		FROM "ag_secret_audits" entry LEFT JOIN "user" person ON person."id" = entry."user_id"
		WHERE entry."scope" = ? AND entry."scope_id" = ?`
	args := []any{target.Scope, target.ScopeID}
	if position != nil {
		var at any = position.At
		if s.pg || database.IsMySQL(s.db) || database.IsOracle(s.db) {
			parsed, err := time.Parse(time.RFC3339Nano, position.At)
			if err != nil {
				return nil, invalidPageToken()
			}
			at = parsed
		}
		query += ` AND (entry."at" < ? OR (entry."at" = ? AND entry."id" < ?))`
		args = append(args, at, at, position.ID)
	}
	pagination := ` LIMIT ?`
	if database.IsOracle(s.db) {
		pagination = ` FETCH FIRST ? ROWS ONLY`
	}
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY entry."at" DESC, entry."id" DESC`+pagination, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []auditEntry{}
	for rows.Next() {
		var entry auditEntry
		var names []byte
		var at timestamp
		if err := rows.Scan(&entry.ID, &at, &entry.Action, &names, &entry.UserID, &entry.UserName, &entry.RunID, &entry.JobID, &entry.RunnerID); err != nil {
			return nil, err
		}
		entry.At = string(at)
		var raw []any
		_ = json.Unmarshal(names, &raw)
		entry.Names = make([]string, 0, len(raw))
		for _, name := range raw {
			if name, ok := name.(string); ok {
				entry.Names = append(entry.Names, name)
			}
		}
		result = append(result, entry)
	}
	return result, rows.Err()
}

type record struct {
	name, sealed         string
	teamOnly, fromRunner bool
}

func load(ctx context.Context, conn Conn, target Target, includeRunner bool) ([]record, error) {
	query := `SELECT "name", "value_encrypted", "team_runners_only", 0 AS from_runner
		FROM "ag_secrets" WHERE "scope" = ? AND "scope_id" = ? ORDER BY "name"`
	args := []any{target.Scope, target.ScopeID}
	if includeRunner {
		// Combine scalar metadata first so the sealed value stays outside the set operation.
		query = `SELECT entry."name", secret."value_encrypted", secret."team_runners_only", entry.from_runner
			FROM (SELECT "id", "name", 0 AS from_runner FROM "ag_secrets" WHERE "scope" = ? AND "scope_id" = ?
			      UNION ALL SELECT NULL, "name", 1 FROM "ag_runner_variables" WHERE "scope" = ? AND "scope_id" = ?) entry
			LEFT JOIN "ag_secrets" secret ON secret."id" = entry."id"
			ORDER BY entry.from_runner, entry."name"`
		args = append(args, target.Scope, target.ScopeID)
	}
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var records []record
	for rows.Next() {
		var record record
		var sealed sql.NullString
		var teamOnly sql.NullBool
		var fromRunner int
		if err := rows.Scan(&record.name, &sealed, &teamOnly, &fromRunner); err != nil {
			return nil, err
		}
		record.sealed = sealed.String
		record.teamOnly = teamOnly.Bool
		record.fromRunner = fromRunner != 0
		records = append(records, record)
	}
	return records, rows.Err()
}

func (s *Service) reveal(ctx context.Context, target Target, userID string) ([]Value, error) {
	values := []Value{}
	err := s.mutate(ctx, target, func(tx *sql.Tx) error {
		records, err := load(ctx, tx, target, false)
		if err != nil || len(records) == 0 {
			return err
		}
		names := make([]string, 0, len(records))
		for _, record := range records {
			value, err := s.open(target, record.name, record.sealed)
			if err != nil {
				return err
			}
			values = append(values, Value{Name: record.name, Value: value})
			names = append(names, record.name)
		}
		return s.audit(ctx, tx, target, "reveal", names, &userID, nil, nil, nil)
	})
	if err != nil {
		return nil, err
	}
	return values, nil
}

type targetRecords struct {
	target  Target
	records []record
}

type PreparedRun struct {
	Names       []string
	Passthrough []string
	TeamOnly    []Ref
	service     *Service
	conn        Conn
	targets     []targetRecords
	passthrough map[string]bool
}

// PrepareRun merges ordered scopes for runner admission without opening any stored value.
func (s *Service) PrepareRun(ctx context.Context, conn Conn, targets []Target) (*PreparedRun, error) {
	p := &PreparedRun{Names: []string{}, Passthrough: []string{}, TeamOnly: []Ref{}, service: s, conn: conn, passthrough: make(map[string]bool)}
	type source struct {
		target Target
		record record
	}
	merged := make(map[string]source)
	order := []string{}
	for _, target := range targets {
		records, err := load(ctx, conn, target, true)
		if err != nil {
			return nil, err
		}
		p.targets = append(p.targets, targetRecords{target: target, records: records})
		for _, record := range records {
			if _, exists := merged[record.name]; !exists {
				order = append(order, record.name)
			}
			merged[record.name] = source{target, record}
		}
	}
	for _, name := range order {
		entry := merged[name]
		if entry.record.fromRunner {
			p.Passthrough = append(p.Passthrough, name)
			p.passthrough[name] = true
			continue
		}
		p.Names = append(p.Names, name)
		if entry.record.teamOnly {
			p.TeamOnly = append(p.TeamOnly, Ref{entry.target.Scope, entry.target.ScopeID, name})
		}
	}
	sort.Strings(p.Names)
	sort.Strings(p.Passthrough)
	return p, nil
}

// Deliver opens the selected values and appends their audit entries in the claim transaction.
func (p *PreparedRun) Deliver(ctx context.Context, runID, runnerID string) ([]Value, error) {
	values := make([]Value, 0, len(p.Names))
	positions := make(map[string]int, len(p.Names))
	for _, layer := range p.targets {
		var names []string
		for _, record := range layer.records {
			if record.fromRunner || p.passthrough[record.name] {
				continue
			}
			value, err := p.service.open(layer.target, record.name, record.sealed)
			if err != nil {
				return nil, err
			}
			if index, seen := positions[record.name]; seen {
				values[index].Value = value
			} else {
				positions[record.name] = len(values)
				values = append(values, Value{Name: record.name, Value: value})
			}
			names = append(names, record.name)
		}
		if len(names) > 0 {
			if err := p.service.audit(ctx, p.conn, layer.target, "deliver", names, nil, &runID, nil, &runnerID); err != nil {
				return nil, err
			}
		}
	}
	return values, nil
}

// ErrJobSecretsNotAllowed tells the claim loop to skip this job for a personal runner.
var ErrJobSecretsNotAllowed = errors.New("the job names variables restricted to shared runners")

// ForJob resolves only the requested variables and verifies runner trust before opening any of them.
func (s *Service) ForJob(ctx context.Context, conn Conn, refs []Ref, jobID, runnerID string) (map[Ref]string, error) {
	values := make(map[Ref]string)
	wanted := make(map[Target]map[string]bool)
	var targets []Target
	for _, ref := range refs {
		target := Target{ref.Scope, ref.ScopeID}
		if wanted[target] == nil {
			wanted[target] = make(map[string]bool)
			targets = append(targets, target)
		}
		wanted[target][ref.Name] = true
	}
	var layers []targetRecords
	teamOnly := false
	for _, target := range targets {
		records, err := load(ctx, conn, target, false)
		if err != nil {
			return nil, err
		}
		selected := records[:0]
		for _, record := range records {
			if wanted[target][record.name] {
				selected = append(selected, record)
				teamOnly = teamOnly || record.teamOnly
			}
		}
		if len(selected) > 0 {
			layers = append(layers, targetRecords{target, selected})
		}
	}
	if teamOnly {
		var trust string
		err := conn.QueryRowContext(ctx, `SELECT "trust" FROM "ag_runners" WHERE "id" = ?`, runnerID).Scan(&trust)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if trust != "team" {
			return nil, ErrJobSecretsNotAllowed
		}
	}
	for _, layer := range layers {
		names := make([]string, 0, len(layer.records))
		for _, record := range layer.records {
			value, err := s.open(layer.target, record.name, record.sealed)
			if err != nil {
				return nil, err
			}
			values[Ref{layer.target.Scope, layer.target.ScopeID, record.name}] = value
			names = append(names, record.name)
		}
		if err := s.audit(ctx, conn, layer.target, "deliver", names, nil, nil, &jobID, &runnerID); err != nil {
			return nil, err
		}
	}
	return values, nil
}
