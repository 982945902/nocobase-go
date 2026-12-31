package secretscli

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/secrets"
)

type tableStore struct {
	name, table, key, column, purpose string
	aadColumns                        []string
	keyInAAD                          bool
	legacyJSON                        bool
}

// The default template's providers register these stores independently of boot.
// SQL uses their physical table and column names rather than the TS logical names.
func registeredStores(cfg config.Config) []tableStore {
	var stores []tableStore
	if cfg.HasPlugin("config") {
		stores = append(stores, tableStore{
			name: "@nocobase/app-plugin-config", table: "config_entries", key: "path", column: "sealed_value",
			purpose: config.EntrySealingPurpose, keyInAAD: true,
		})
	}
	if cfg.HasPlugin("notification-web-push") {
		stores = append(stores, tableStore{
			name: "web-push/subscriptions", table: "web_push_subscriptions", key: "id", column: "subscription_sealed",
			purpose: "web-push/subscription", keyInAAD: true, aadColumns: []string{"user_id"},
		})
	}
	if cfg.HasPlugin("agents") {
		stores = append(stores, tableStore{
			name: "@nocobase/app-plugin-agents/variables", table: "ag_secrets", key: "id", column: "value_encrypted",
			purpose: "@nocobase/app-plugin-agents/variables", aadColumns: []string{"scope", "scope_id", "name"},
		}, tableStore{
			name: "@nocobase/app-plugin-agents/model-services", table: "ag_model_services", key: "name", column: "api_key_encrypted",
			purpose: "@nocobase/app-plugin-agents/model-service-keys", keyInAAD: true,
		})
	}
	if cfg.HasPlugin("mail") {
		stores = append(stores, tableStore{
			name: "mail/credentials", table: "mail_credentials", key: "reference", column: "value",
			purpose: "@nocobase/app-plugin-mail/credentials", keyInAAD: true, aadColumns: []string{"purpose"}, legacyJSON: true,
		})
	}
	return stores
}

type statusReport struct {
	Name        string         `json:"name"`
	Total       int            `json:"total"`
	ByVersion   map[string]int `json:"byVersion"`
	NeedsReseal int            `json:"needsReseal"`
	Legacy      int            `json:"legacy,omitempty"`
	versions    []string
}

type statusResult struct {
	CurrentVersion int            `json:"currentVersion"`
	Stores         []statusReport `json:"stores"`
	NeedsReseal    int            `json:"needsReseal"`
}

type rotationReport struct {
	Name        string `json:"name"`
	Resealed    int    `json:"resealed"`
	Failed      int    `json:"failed"`
	NeedsReseal int    `json:"needsReseal"`
}

type rotationResult struct {
	DryRun         bool             `json:"dryRun"`
	CurrentVersion int              `json:"currentVersion"`
	Stores         []rotationReport `json:"stores"`
	Resealed       int              `json:"resealed"`
	Failed         int              `json:"failed"`
}

func storeError(store tableStore, action string) error {
	return failure("UNEXPECTED", fmt.Sprintf("Could not %s secrets store %s.", action, store.name))
}

func (o options) statusStores(ctx context.Context, db *database.Manager, stores []tableStore, current int, log io.Writer) (any, string, error) {
	result := statusResult{CurrentVersion: current, Stores: make([]statusReport, 0, len(stores))}
	for _, store := range stores {
		conn, err := db.Open(ctx, "")
		if err != nil {
			return nil, "", storeError(store, "read")
		}
		report, err := store.status(ctx, conn, o.batchSize, current)
		if err != nil {
			return nil, "", storeError(store, "read")
		}
		result.Stores = append(result.Stores, report)
		result.NeedsReseal += report.NeedsReseal
	}
	if _, err := fmt.Fprintf(log, "Current key version: %d\n", current); err != nil {
		return nil, "", err
	}
	if len(stores) == 0 {
		if _, err := fmt.Fprintln(log, "No secrets stores are registered."); err != nil {
			return nil, "", err
		}
	}
	for _, report := range result.Stores {
		if _, err := fmt.Fprintf(log, "%s: %d sealed (%s), %d to reseal\n", report.Name, report.Total, report.formatVersions(), report.NeedsReseal); err != nil {
			return nil, "", err
		}
	}
	return result, "success", nil
}

func (o options) rotateStores(ctx context.Context, db *database.Manager, stores []tableStore, keys []config.SecretKey, current int, log io.Writer) (any, string, error) {
	result := rotationResult{DryRun: o.dryRun, CurrentVersion: current, Stores: make([]rotationReport, 0, len(stores))}
	verb := "resealed"
	if o.dryRun {
		verb = "to reseal"
	}
	for _, store := range stores {
		conn, err := db.Open(ctx, "")
		if err != nil {
			return nil, "", storeError(store, "read")
		}
		keyring, err := secrets.New(keys, store.purpose)
		if err != nil {
			return nil, "", storeError(store, "prepare")
		}
		report, err := store.rotate(ctx, conn, o.batchSize, current, o.dryRun, keyring)
		if err != nil {
			return nil, "", storeError(store, "rotate")
		}
		result.Stores = append(result.Stores, report)
		result.Resealed += report.Resealed
		result.Failed += report.Failed
		line := fmt.Sprintf("%s: %d %s", report.Name, report.Resealed, verb)
		if report.Failed != 0 {
			line += fmt.Sprintf(", %d could not be opened", report.Failed)
		}
		if _, err := fmt.Fprintln(log, line); err != nil {
			return nil, "", err
		}
	}
	if result.Failed != 0 {
		err := failure("SECRETS_RESEAL_FAILED", fmt.Sprintf("%d stored secret(s) could not be opened with any configured key and were left as they were.", result.Failed), "Add the key that sealed them back to secrets.keys, then run secrets rotate again.")
		err.Details = result
		return nil, "", err
	}
	status, summary := "success", "resealed"
	if o.dryRun {
		summary = "would be resealed"
	}
	if o.dryRun || result.Resealed == 0 {
		status = "success-noop"
	}
	if _, err := fmt.Fprintf(log, "%d value(s) %s under key version %d.\n", result.Resealed, summary, current); err != nil {
		return nil, "", err
	}
	return result, status, nil
}

// A status scan inspects only envelope shape, never whether a value can be opened.
var sealedShape = regexp.MustCompile(`^nbs1\.([0-9]+)\.([A-Za-z0-9_-]{16,17})\.([A-Za-z0-9_-]{22,23})\.[A-Za-z0-9_-]*$`)

func (s tableStore) classify(value string) (label string, version int) {
	if match := sealedShape.FindStringSubmatch(value); match != nil {
		if version, err := strconv.ParseUint(match[1], 10, 53); err == nil {
			return match[1], int(version)
		}
	}
	if s.legacyJSON && json.Valid([]byte(value)) {
		return "legacy", -1
	}
	return "malformed", -1
}

func (s tableStore) status(ctx context.Context, db *sql.DB, batchSize, current int) (statusReport, error) {
	report := statusReport{Name: s.name, ByVersion: map[string]int{}}
	err := s.scan(ctx, db, batchSize, func(row secretRow) error {
		label, version := s.classify(row.value)
		if report.ByVersion[label] == 0 {
			report.versions = append(report.versions, label)
		}
		report.Total++
		report.ByVersion[label]++
		if label == "legacy" {
			report.Legacy++
		}
		if label != "malformed" && version != current {
			report.NeedsReseal++
		}
		return nil
	})
	return report, err
}

func (r statusReport) formatVersions() string {
	if len(r.versions) == 0 {
		return "none"
	}
	// Place integer property names first, as Object.entries does for the original report.
	propertyIndex := func(label string) uint64 {
		n, err := strconv.ParseUint(label, 10, 32)
		if err != nil || strconv.FormatUint(n, 10) != label {
			return 1<<32 - 1
		}
		return n
	}
	slices.SortStableFunc(r.versions, func(a, b string) int {
		return int(propertyIndex(a)) - int(propertyIndex(b))
	})
	var text strings.Builder
	for i, label := range r.versions {
		if i > 0 {
			text.WriteString(", ")
		}
		if label != "legacy" && label != "malformed" {
			text.WriteByte('v')
		}
		fmt.Fprintf(&text, "%s: %d", label, r.ByVersion[label])
	}
	return text.String()
}

func (s tableStore) rotate(ctx context.Context, db *sql.DB, batchSize, current int, dryRun bool, keyring secrets.Keyring) (rotationReport, error) {
	report := rotationReport{Name: s.name}
	update := fmt.Sprintf(`UPDATE "%s" SET "%s" = ? WHERE "%s" = ? AND "%s" = ?`, s.table, s.column, s.key, s.column)
	for _, column := range s.aadColumns {
		update += fmt.Sprintf(` AND "%s" IS NOT DISTINCT FROM ?`, column)
	}
	err := s.scan(ctx, db, batchSize, func(row secretRow) error {
		label, version := s.classify(row.value)
		if label == "malformed" || version == current {
			return nil
		}
		aad := make([]string, 0, len(row.context)+1)
		if s.keyInAAD {
			aad = append(aad, fmt.Sprint(row.key))
		}
		for _, value := range row.context {
			if value.Valid {
				aad = append(aad, value.String)
			} else {
				aad = append(aad, "null")
			}
		}
		plaintext := row.value
		if label != "legacy" {
			var err error
			plaintext, err = keyring.Open(row.value, aad...)
			if err != nil {
				report.Failed++
				return nil
			}
		}
		if dryRun {
			report.Resealed++
			return nil
		}
		sealed, err := keyring.Seal(plaintext, aad...)
		if err != nil {
			return err
		}
		params := make([]any, 0, 3+len(row.context))
		params = append(params, sealed, row.key, row.value)
		for _, value := range row.context {
			params = append(params, value)
		}
		result, err := db.ExecContext(ctx, update, params...)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if count > 0 {
			report.Resealed++
		}
		return err
	})
	if err != nil {
		return report, err
	}
	status, err := s.status(ctx, db, batchSize, current)
	report.NeedsReseal = status.NeedsReseal
	return report, err
}

type secretRow struct {
	key     any
	value   string
	context []sql.NullString
}

func (s tableStore) scan(ctx context.Context, db *sql.DB, batchSize int, handle func(secretRow) error) error {
	selection := fmt.Sprintf(`SELECT "%s", "%s"`, s.key, s.column)
	for _, column := range s.aadColumns {
		selection += fmt.Sprintf(`, "%s"`, column)
	}
	selection += fmt.Sprintf(` FROM "%s" WHERE "%s" IS NOT NULL AND "%s" <> ''`, s.table, s.column, s.column)
	order := fmt.Sprintf(` ORDER BY "%s" LIMIT ?`, s.key)
	first, next := selection+order, selection+fmt.Sprintf(` AND "%s" > ?`, s.key)+order
	batch := make([]secretRow, 0, min(batchSize, 200))
	var last any
	for {
		query, params := first, []any{batchSize}
		if last != nil {
			query, params = next, []any{last, batchSize}
		}
		var err error
		batch, err = readBatch(ctx, db, query, params, batch[:0], len(s.aadColumns))
		if err != nil {
			return err
		}
		for _, row := range batch {
			if err := handle(row); err != nil {
				return err
			}
		}
		if len(batch) < batchSize {
			return nil
		}
		last = batch[len(batch)-1].key
	}
}

func readBatch(ctx context.Context, db *sql.DB, query string, params []any, batch []secretRow, contextSize int) ([]secretRow, error) {
	rows, err := db.QueryContext(ctx, query, params...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	dest := make([]any, 2+contextSize)
	for rows.Next() {
		row := secretRow{context: make([]sql.NullString, contextSize)}
		dest[0], dest[1] = &row.key, &row.value
		for i := range row.context {
			dest[i+2] = &row.context[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		batch = append(batch, row)
	}
	return batch, rows.Err()
}
