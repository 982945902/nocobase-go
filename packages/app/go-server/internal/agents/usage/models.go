package usage

import (
	"context"
	"database/sql"
	"math"
	"slices"
	"strings"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

type modelKey struct {
	Purpose string `json:"purpose"`
	Source  string `json:"source"`
	Service string `json:"modelService"`
	Model   string `json:"model"`
}

type modelCounts struct {
	Calls  int64   `json:"calls"`
	Input  float64 `json:"inputTokens"`
	Output float64 `json:"outputTokens"`
	Cost   costs   `json:"cost"`
}

type modelRow struct {
	modelKey
	modelCounts
	Units float64 `json:"units"`
}

type modelDay struct {
	Day string `json:"day"`
	modelCounts
}

type modelReport struct {
	From       string     `json:"from"`
	To         string     `json:"to"`
	Rows       []modelRow `json:"rows"`
	Daily      []modelDay `json:"daily"`
	LegacyChat []modelRow `json:"legacyChat"`
}

func (s service) modelUsage(ctx context.Context, who caller, q query) (modelReport, error) {
	out := modelReport{
		From: q.start.Format(dayLayout), To: q.end.AddDate(0, 0, -1).Format(dayLayout),
		Rows: []modelRow{}, Daily: []modelDay{}, LegacyChat: []modelRow{},
	}
	if !who.allRuns {
		return out, nil
	}
	book, err := s.listPrices(ctx)
	if err != nil {
		return out, err
	}
	days := make(map[string]int)
	for day := q.start; day.Before(q.end); day = day.AddDate(0, 0, 1) {
		label := day.Format(dayLayout)
		days[label] = len(out.Daily)
		out.Daily = append(out.Daily, modelDay{Day: label})
	}
	rows, err := s.db.QueryContext(ctx, `SELECT "purpose", "source", "model_service", "model", "day", COUNT(*),
		SUM("units"), SUM("input_tokens"), SUM("output_tokens"), SUM("cache_read_tokens"), SUM("cache_write_tokens")
		FROM "ag_model_usage" WHERE "created_at" >= ? AND "created_at" < ?
		GROUP BY "purpose", "source", "model_service", "model", "day"`, s.dateBounds(q)...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	groups := make(map[modelKey]*modelRow)
	for rows.Next() {
		var key modelKey
		var day sql.NullString
		var calls int64
		var units float64
		var usage tokens
		if err := rows.Scan(&key.Purpose, &key.Source, &key.Service, &key.Model, &day, &calls,
			&units, &usage.Input, &usage.Output, &usage.CacheRead, &usage.CacheWrite); err != nil {
			return out, err
		}
		// These counters include cached input and reasoning output. Only cached
		// input is removed from the base rate, since it has its own rates.
		usage.Input = max(0, usage.Input)
		usage.Output = max(0, usage.Output)
		usage.CacheRead = max(0, usage.CacheRead)
		usage.CacheWrite = max(0, usage.CacheWrite)
		price := book.price(source{tool: "online", service: sql.NullString{String: key.Service, Valid: true}, model: sql.NullString{String: key.Model, Valid: true}})
		var amount float64
		if price != nil {
			priced := usage
			priced.Input = max(0, usage.Input-usage.CacheRead-usage.CacheWrite)
			amount = roundCost(price.cost(priced))
		}
		group := groups[key]
		if group == nil {
			group = &modelRow{modelKey: key}
			groups[key] = group
		}
		group.Units += math.Round(max(0, units))
		group.add(calls, usage, price, amount)
		if index, ok := days[day.String]; ok && !legacySource(key.Source) {
			out.Daily[index].add(calls, usage, price, amount)
		}
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	for _, row := range groups {
		if legacySource(row.Source) {
			out.LegacyChat = append(out.LegacyChat, *row)
		} else {
			out.Rows = append(out.Rows, *row)
		}
	}
	c := collate.New(language.English)
	compare := func(a, b modelRow) int {
		if cmp := c.CompareString(a.Purpose, b.Purpose); cmp != 0 {
			return cmp
		}
		if cmp := c.CompareString(a.Source, b.Source); cmp != 0 {
			return cmp
		}
		if cmp := c.CompareString(a.Service, b.Service); cmp != 0 {
			return cmp
		}
		return c.CompareString(a.Model, b.Model)
	}
	slices.SortFunc(out.Rows, compare)
	slices.SortFunc(out.LegacyChat, compare)
	return out, nil
}

func (c *modelCounts) add(calls int64, usage tokens, price *rates, amount float64) {
	c.Calls += calls
	c.Input += usage.Input
	c.Output += usage.Output
	if price != nil {
		if c.Cost == nil {
			c.Cost = make(costs)
		}
		c.Cost[price.currency] = roundCost(c.Cost[price.currency] + amount)
	}
}

func legacySource(source string) bool {
	suffix, found := strings.CutPrefix(source, "agents.online")
	return found && (suffix == "" || strings.ContainsRune(":@#", rune(suffix[0])))
}
