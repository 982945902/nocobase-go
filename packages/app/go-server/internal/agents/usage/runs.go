package usage

import (
	"context"
	"database/sql"
	"slices"
	"strings"
)

type tokenCost struct {
	tokens
	Cost costs `json:"cost"`
}

type usageRow struct {
	Key        string  `json:"key"`
	Name       *string `json:"name"`
	Runs       int     `json:"runs"`
	Duration   float64 `json:"durationMs"`
	Reasoning  float64 `json:"reasoningTokens"`
	PricedRuns int     `json:"pricedRuns"`
	tokenCost
}

type usagePoint struct {
	Day string `json:"day"`
	tokenCost
	Series []usageSeries `json:"series,omitempty"`
}

type usageSeries struct {
	Key string `json:"key"`
	tokenCost
}

type usageReport struct {
	From           string       `json:"from"`
	To             string       `json:"to"`
	GroupBy        string       `json:"groupBy"`
	Rows           []usageRow   `json:"rows"`
	Totals         usageRow     `json:"totals"`
	Daily          []usagePoint `json:"daily"`
	UnpricedModels []string     `json:"unpricedModels"`
}

type usageRecord struct {
	run
	source
	tokens
	day, name sql.NullString
	reasoning float64
}

type usageGroup struct {
	usageRow
	runs          map[string]bool
	firstCurrency string
}

func (g *usageGroup) add(record usageRecord, price *rates) {
	g.tokenCost.add(record.tokens, price)
	g.Reasoning += record.reasoning
	if price != nil && g.firstCurrency == "" {
		g.firstCurrency = price.currency
	}
	priced, exists := g.runs[record.id]
	if !exists {
		priced = price != nil
		g.Runs++
		g.Duration += record.duration
		if priced {
			g.PricedRuns++
		}
	} else if priced && price == nil {
		priced = false
		g.PricedRuns--
	}
	g.runs[record.id] = priced
}

func (g *usageGroup) firstCost() float64 {
	if g.Cost == nil {
		return -1
	}
	return g.Cost[g.firstCurrency]
}

func (g *usageGroup) totalTokens() float64 {
	return g.Input + g.Output + g.CacheRead + g.CacheWrite
}

func (t *tokenCost) add(usage tokens, price *rates) {
	t.Input += usage.Input
	t.Output += usage.Output
	t.CacheRead += usage.CacheRead
	t.CacheWrite += usage.CacheWrite
	if price != nil {
		if t.Cost == nil {
			t.Cost = make(costs)
		}
		t.Cost[price.currency] += price.cost(usage)
	}
}

func groupKey(by string, rec usageRecord, fact SubjectFacts, shown bool) (string, *string) {
	switch by {
	case "day":
		if rec.day.Valid && rec.day.String != "" {
			return rec.day.String, &rec.day.String
		}
		return "", nil
	case "person":
		return rec.actor, optionalString(rec.name)
	case "type":
		return rec.kind, nil
	case "agent":
		return rec.agent, optionalString(rec.name)
	case "tool", "model":
		return rec.source.key(by), optionalString(rec.name)
	case "subject":
		if shown {
			return rec.subject.kind + ":" + rec.subject.id, &fact.Label
		}
	case "group":
		if shown && fact.Group != nil {
			return fact.Group.ID, &fact.Group.Name
		}
	}
	return "", nil
}

func optionalString(value sql.NullString) *string {
	if value.Valid {
		return &value.String
	}
	return nil
}

func (s service) runUsage(ctx context.Context, who caller, q query) (usageReport, error) {
	to := q.end.AddDate(0, 0, -1).Format(dayLayout)
	out := usageReport{From: q.start.Format(dayLayout), To: to, GroupBy: q.groupBy,
		Rows: []usageRow{}, Daily: []usagePoint{}, UnpricedModels: []string{}}
	scope, args := s.runScope(who, q)
	facts, err := s.describeSubjects(ctx, who, scope, args)
	if err != nil {
		return out, err
	}
	book, err := s.listPrices(ctx)
	if err != nil {
		return out, err
	}
	rows, err := s.runRecords(ctx, q.groupBy, scope, args)
	if err != nil {
		return out, err
	}
	defer rows.Close()

	totals := usageGroup{usageRow: usageRow{Key: "total"}, runs: make(map[string]bool)}
	byKey := make(map[string]*usageGroup)
	var groups []*usageGroup
	days := make(map[string]*tokenCost)
	series := make(map[string]map[string]*tokenCost)
	resolver := newPriceResolver(book)
	unpriced := make(map[string]bool)
	firstDay := ""
	for rows.Next() {
		var rec usageRecord
		var owner sql.NullString
		if err := rows.Scan(&rec.id, &rec.agent, &rec.kind, &rec.actor, &owner,
			&rec.subject.kind, &rec.subject.id, &rec.duration, &rec.tool, &rec.service,
			&rec.model, &rec.day, &rec.name, &rec.Input, &rec.Output, &rec.CacheRead,
			&rec.CacheWrite, &rec.reasoning); err != nil {
			return out, err
		}
		rec.owner = owner.String
		fact, count, shown := s.subjectAccess(who, rec.run, facts)
		if !count || (q.subject != "" && !shown) ||
			(q.groupID != "" && (!shown || fact.Group == nil || fact.Group.ID != q.groupID)) {
			continue
		}
		key, name := groupKey(q.groupBy, rec, fact, shown)
		group := byKey[key]
		if group == nil {
			group = &usageGroup{usageRow: usageRow{Key: key, Name: name}, runs: make(map[string]bool)}
			groups = append(groups, group)
			byKey[key] = group
		}
		priced := resolver.price(rec.source)
		if priced.rates == nil {
			unpriced[priced.label] = true
		}
		group.add(rec, priced.rates)
		totals.add(rec, priced.rates)
		if day := rec.day.String; day != "" {
			if firstDay == "" || day < firstDay {
				firstDay = day
			}
			addDayTokens(days, day, rec.tokens, priced.rates)
			if q.series {
				if series[day] == nil {
					series[day] = make(map[string]*tokenCost)
				}
				addDayTokens(series[day], key, rec.tokens, priced.rates)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if q.unbounded {
		out.From = firstDay
		if firstDay == "" {
			out.From = to
		}
	}
	totals.Cost.round()
	out.Totals = totals.usageRow
	for _, group := range groups {
		group.Cost.round()
	}
	slices.SortStableFunc(groups, func(a, b *usageGroup) int {
		if q.groupBy == "day" {
			return strings.Compare(a.Key, b.Key)
		}
		if a.firstCost() != b.firstCost() {
			return descending(a.firstCost(), b.firstCost())
		}
		return descending(a.totalTokens(), b.totalTokens())
	})
	for _, group := range groups {
		out.Rows = append(out.Rows, group.usageRow)
	}
	for day, acc := range days {
		acc.Cost.round()
		point := usagePoint{Day: day, tokenCost: *acc}
		if q.series {
			for _, group := range groups {
				if acc := series[day][group.Key]; acc != nil {
					acc.Cost.round()
					point.Series = append(point.Series, usageSeries{Key: group.Key, tokenCost: *acc})
				}
			}
		}
		out.Daily = append(out.Daily, point)
	}
	slices.SortFunc(out.Daily, func(a, b usagePoint) int { return strings.Compare(a.Day, b.Day) })
	for label := range unpriced {
		out.UnpricedModels = append(out.UnpricedModels, label)
	}
	slices.Sort(out.UnpricedModels)
	return out, nil
}

func addDayTokens(groups map[string]*tokenCost, key string, usage tokens, price *rates) {
	acc := groups[key]
	if acc == nil {
		acc = &tokenCost{}
		groups[key] = acc
	}
	acc.add(usage, price)
}

func descending(a, b float64) int {
	if a > b {
		return -1
	}
	if a < b {
		return 1
	}
	return 0
}

func (s service) runRecords(ctx context.Context, groupBy, scope string, args []any) (*sql.Rows, error) {
	from, where, _ := strings.Cut(scope, "\n\tWHERE")
	var names string
	label := "NULL"
	switch groupBy {
	case "agent":
		names = ` LEFT JOIN "ag_agents" a ON a."id" = r."agent_id"
		LEFT JOIN "ag_model_services" svc ON svc."name" = r."model_service" AND r."agent_type" = 'online'`
		label = `COALESCE(a."name", CASE WHEN r."agent_type" = 'online' AND NULLIF(r."agent_id", '') IS NOT NULL THEN
			CONCAT(CONCAT(COALESCE(svc."title", r."model_service", ''), CASE WHEN NULLIF(COALESCE(svc."title", r."model_service"), '') IS NOT NULL
			AND NULLIF(r."model", '') IS NOT NULL THEN ' · ' ELSE '' END), COALESCE(r."model", '')) END)`
	case "person":
		names = ` LEFT JOIN "user" p ON p."id" = r."actor_user_id"`
		label = `p."name"`
	case "model", "tool":
		names = ` LEFT JOIN "ag_model_services" svc ON svc."name" = u."model_service" AND u."tool" = 'online'`
		if groupBy == "model" {
			label = `CASE WHEN u."tool" = 'online' AND NULLIF(u."model_service", '') IS NOT NULL AND NULLIF(u."model", '') IS NOT NULL
				THEN CONCAT(CONCAT(u."model", ' · '), COALESCE(svc."title", u."model_service")) END`
		} else {
			label = `CASE WHEN u."tool" = 'online' AND NULLIF(u."model_service", '') IS NOT NULL THEN COALESCE(svc."title", u."model_service") END`
		}
	}
	groupColumns := `r."id", r."agent_id", r."agent_type", r."actor_user_id", r."owner_user_id",
		r."subject_kind", r."subject_id", r."duration_ms", u."tool", u."model_service", u."model", u."day"`
	if label != "NULL" {
		groupColumns += ", " + label
	}
	return s.db.QueryContext(ctx, `SELECT r."id", r."agent_id", r."agent_type", r."actor_user_id",
		r."owner_user_id", r."subject_kind", r."subject_id", COALESCE(r."duration_ms", 0),
		u."tool", u."model_service", u."model", u."day", `+label+`,
		SUM(u."input_tokens"), SUM(u."output_tokens"), SUM(u."cache_read_tokens"), SUM(u."cache_write_tokens"), SUM(u."reasoning_tokens")`+
		from+names+" WHERE"+where+" GROUP BY "+groupColumns+` ORDER BY MIN(u."id")`, args...)
}
