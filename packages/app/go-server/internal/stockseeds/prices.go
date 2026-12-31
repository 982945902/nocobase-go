package stockseeds

import (
	"context"
	"time"

	"github.com/google/uuid"

	"nocobase.local/server/internal/migration"
)

type price struct {
	model                      string
	input, output, read, write float64
	note                       string
}

type priceGroup struct {
	source string
	tools  []string
	prices []price
}

// The October 2026 standard-tier prices are in USD per million tokens.
var defaultPrices = []priceGroup{
	{
		source: "Anthropic pricing, 2026-10-01",
		tools:  []string{"claude", "opencode", "pi"},
		prices: []price{
			{"claude-fable-5-1*", 10, 50, 0.25, 12.5, ""},
			{"claude-fable-5*", 10, 50, 1, 12.5, ""},
			{"claude-mythos-5-1*", 10, 50, 0.25, 12.5, ""},
			{"claude-mythos-5*", 10, 50, 1, 12.5, ""},
			{"claude-opus-5-5*", 4, 20, 0.2, 5, ""},
			{"claude-opus-5*", 5, 25, 0.5, 6.25, ""},
			{"claude-opus-4-8*", 5, 25, 0.5, 6.25, ""},
			{"claude-opus-4-7*", 5, 25, 0.5, 6.25, ""},
			{"claude-opus-4-6*", 5, 25, 0.5, 6.25, ""},
			{"claude-opus-4-5*", 5, 25, 0.5, 6.25, ""},
			{"claude-opus-4*", 15, 75, 1.5, 18.75, "Opus 4 and 4.1"},
			{"claude-sonnet-5*", 2, 10, 0.2, 2.5, ""},
			{"claude-sonnet-4*", 3, 15, 0.3, 3.75, ""},
			{"claude-haiku-4-5*", 1, 5, 0.1, 1.25, ""},
			{"claude-3-5-haiku*", 0.8, 4, 0.08, 1, ""},
		},
	},
	{
		source: "OpenAI pricing, 2026-10-01",
		tools:  []string{"codex", "opencode", "pi"},
		prices: []price{
			{"gpt-6-astra*", 10, 50, 1, 12.5, ""},
			{"gpt-6.1-sol*", 2, 10, 0.1, 2.5, ""},
			{"gpt-6-sol*", 2, 10, 0.2, 2.5, ""},
			{"gpt-6-luna*", 0.1, 0.5, 0.01, 0.125, ""},
			{"gpt-5.6-sol*", 4, 20, 0.4, 5, "Promotional at least until 2026-11-21"},
			{"gpt-5.6-terra*", 2, 12, 0.2, 2.5, ""},
			{"gpt-5.6-luna*", 0.2, 1.2, 0.02, 0.25, ""},
			{"gpt-5.5-pro*", 30, 180, 0, 0, ""},
			{"gpt-5.5*", 5, 30, 0.5, 0, ""},
			{"gpt-5.4-pro*", 30, 180, 0, 0, ""},
			{"gpt-5.4-mini*", 0.75, 4.5, 0.075, 0, ""},
			{"gpt-5.4-nano*", 0.2, 1.25, 0.02, 0, ""},
			{"gpt-5.4*", 2.5, 15, 0.25, 0, ""},
			{"gpt-5.3-codex*", 1.75, 14, 0.175, 0, ""},
			{"gpt-5.2-pro*", 21, 168, 0, 0, ""},
			{"gpt-5.2*", 1.75, 14, 0.175, 0, ""},
			{"gpt-5.1-codex-mini*", 0.25, 2, 0.025, 0, ""},
			{"gpt-5.1*", 1.25, 10, 0.125, 0, ""},
			{"gpt-5-pro*", 15, 120, 0, 0, ""},
			{"gpt-5-mini*", 0.25, 2, 0.025, 0, ""},
			{"gpt-5-nano*", 0.05, 0.4, 0.005, 0, ""},
			{"gpt-5-codex*", 1.25, 10, 0.125, 0, ""},
			{"gpt-5", 1.25, 10, 0.125, 0, ""},
			{"gpt-5-20*", 1.25, 10, 0.125, 0, ""},
			{"o3-mini*", 1.1, 4.4, 0.55, 0, ""},
			{"o3*", 2, 8, 0.5, 0, ""},
			{"o4-mini*", 1.1, 4.4, 0.275, 0, ""},
			{"gpt-4.1-mini*", 0.4, 1.6, 0.1, 0, ""},
			{"gpt-4.1-nano*", 0.1, 0.4, 0.025, 0, ""},
			{"gpt-4.1*", 2, 8, 0.5, 0, ""},
			{"gpt-4o-mini*", 0.15, 0.6, 0.075, 0, ""},
			{"gpt-4o*", 2.5, 10, 1.25, 0, ""},
		},
	},
	{
		source: "Gemini API pricing (≤200K prompts), 2026-10-01",
		tools:  []string{"opencode", "pi"},
		prices: []price{
			{"gemini-3.8-flash*", 0.75, 3.75, 0.075, 0, "Promotional until 2026-12-31, then 1.50 / 7.50"},
			{"gemini-3.7-flash*", 0.75, 3.75, 0.075, 0, "Promotional until 2026-12-31, then 1.50 / 7.50"},
			{"gemini-3.6-flash*", 0.75, 3.75, 0.075, 0, "Promotional until 2026-12-31, then 1.50 / 7.50"},
			{"gemini-3.5-flash-lite*", 0.3, 2.5, 0.03, 0, ""},
			{"gemini-3.5-flash*", 1.5, 9, 0.15, 0, ""},
			{"gemini-3.1-pro*", 2, 12, 0.2, 0, ""},
			{"gemini-3.1-flash-lite*", 0.25, 1.5, 0.025, 0, ""},
			{"gemini-3-flash*", 0.5, 3, 0.05, 0, ""},
			{"gemini-2.5-pro*", 1.25, 10, 0.125, 0, ""},
			{"gemini-2.5-flash-lite*", 0.1, 0.4, 0.01, 0, ""},
			{"gemini-2.5-flash*", 0.3, 2.5, 0.03, 0, ""},
		},
	},
}

func defaultModelPrices(ctx context.Context, conn migration.Conn) error {
	now := now(conn)
	for _, group := range defaultPrices {
		for _, tool := range group.tools {
			for _, row := range group.prices {
				note := group.source
				if row.note != "" {
					note = row.note + ". " + note
				}
				if err := insertPrice(ctx, conn, uuid.NewString(), tool, row.model, row, note, now); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func gpt62ModelPrices(ctx context.Context, conn migration.Conn) error {
	prices := []price{
		{"gpt-6.2-astra", 8, 40, 0.4, 10, ""},
		{"gpt-6.2-sol", 2, 10, 0.1, 2.5, ""},
	}
	const note = "OpenAI Standard short context and 30-minute cache writes, 2026-11-21"
	now := timestamp(conn, time.Now().UTC(), "2006-01-02T15:04:05.000Z")
	for _, tool := range []string{"codex", "opencode", "pi"} {
		for _, row := range prices {
			id := "default-" + tool + "-" + row.model
			if err := insertPrice(ctx, conn, id, tool, row.model+"*", row, note, now); err != nil {
				return err
			}
		}
	}
	return nil
}

func insertPrice(ctx context.Context, conn migration.Conn, id, tool, model string, row price, note, now string) error {
	const oracleInstant = `TO_TIMESTAMP_TZ(? || '+00:00', 'YYYY-MM-DD"T"HH24:MI:SS.FF3TZH:TZM')`
	const mssqlInstant = `TODATETIMEOFFSET(` + mssqlTimestamp + `, '+00:00')`
	insert := `INSERT INTO ag_model_prices
		(id, tool, model_service, model, input_per_m, output_per_m, cache_read_per_m, cache_write_per_m,
		 currency, note, created_at, updated_at)
		SELECT ?, ?, NULL, ?, ?, ?, ?, ?, 'USD', ?, ?, ?
		FROM (SELECT 1) candidate
		LEFT JOIN ag_model_prices existing ON existing.tool = ? AND existing.model = ?
		WHERE existing.id IS NULL`
	switch {
	case isOracle(conn):
		insert = `INSERT INTO "ag_model_prices"
			("id", "tool", "model_service", "model", "input_per_m", "output_per_m", "cache_read_per_m", "cache_write_per_m",
			 "currency", "note", "created_at", "updated_at")
			SELECT ?, ?, NULL, ?, ?, ?, ?, ?, 'USD', ?, ` + oracleInstant + `, ` + oracleInstant + ` FROM dual
			WHERE NOT EXISTS (SELECT 1 FROM "ag_model_prices" WHERE "tool" = ? AND "model" = ?)`
	case isMSSQL(conn):
		insert = `INSERT INTO [ag_model_prices]
			([id], [tool], [model_service], [model], [input_per_m], [output_per_m], [cache_read_per_m], [cache_write_per_m],
			 [currency], [note], [created_at], [updated_at])
			SELECT ?, ?, NULL, ?, ?, ?, ?, ?, N'USD', ?, ` + mssqlInstant + `, ` + mssqlInstant + `
			WHERE NOT EXISTS (SELECT 1 FROM [ag_model_prices] WITH (UPDLOCK, HOLDLOCK) WHERE [tool] = ? AND [model] = ?)`
	}
	_, err := conn.ExecContext(ctx, insert, id, tool, model, row.input, row.output, row.read, row.write, note, now, now, tool, model)
	return err
}
