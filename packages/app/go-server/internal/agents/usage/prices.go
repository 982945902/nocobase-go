package usage

import (
	"context"
	"database/sql"
	"math"
	"regexp"
	"strings"
)

type source struct {
	tool           string
	service, model sql.NullString
}

func (s source) key(groupBy string) string {
	if groupBy == "tool" {
		if s.tool == "online" {
			return s.tool + "|" + s.service.String
		}
		return s.tool
	}
	if s.model.String == "" {
		return ""
	}
	return strings.Join([]string{s.tool, s.service.String, s.model.String}, "|")
}

func (s source) label() string {
	name := s.tool
	if s.tool == "online" && s.service.Valid {
		name = s.service.String
	}
	return s.model.String + " (" + name + ")"
}

type rates struct {
	input, output, cacheRead, cacheWrite float64
	currency                             string
}

type priceSource struct {
	tool    string
	service sql.NullString
}

type priceRule struct {
	rates
	model       string
	pattern     *regexp.Regexp
	specificity int
}

type priceBook struct {
	rules         map[priceSource][]priceRule
	subscriptions map[string]bool
}

func (s service) listPrices(ctx context.Context) (priceBook, error) {
	book := priceBook{rules: make(map[priceSource][]priceRule), subscriptions: make(map[string]bool)}
	rows, err := s.db.QueryContext(ctx, `SELECT "tool", "model_service", "model", "input_per_m", "output_per_m",
		"cache_read_per_m", "cache_write_per_m", "currency", 0 AS subscription FROM "ag_model_prices"
		UNION ALL SELECT "tool", NULL, '', 0, 0, 0, 0, 'USD', 1 FROM "ag_tool_subscriptions"
		ORDER BY "tool", "model"`)
	if err != nil {
		return book, err
	}
	defer rows.Close()
	for rows.Next() {
		var key priceSource
		var rule priceRule
		var model sql.NullString
		var subscription int
		if err := rows.Scan(&key.tool, &key.service, &model, &rule.input, &rule.output,
			&rule.cacheRead, &rule.cacheWrite, &rule.currency, &subscription); err != nil {
			return book, err
		}
		rule.model = model.String
		switch {
		case subscription != 0:
			book.subscriptions[key.tool] = true
			continue
		case key.tool == "online":
			rule.model = strings.ToLower(strings.TrimSpace(rule.model))
		case strings.Contains(rule.model, "*"):
			rule.specificity = utf16Length(strings.ReplaceAll(rule.model, "*", ""))
			pattern := strings.ReplaceAll(regexp.QuoteMeta(rule.model), `\*`, `.*`)
			rule.pattern, err = regexp.Compile("(?i)^(?:" + pattern + ")$")
			if err != nil {
				return book, err
			}
		default:
			rule.specificity = math.MaxInt
		}
		book.rules[key] = append(book.rules[key], rule)
	}
	return book, rows.Err()
}

var subscriptionRates = rates{currency: "USD"}
var bracketSuffix = regexp.MustCompile(`\[[^\]]*\]$`)

func (b priceBook) price(s source) *rates {
	if s.model.String == "" {
		return nil
	}
	if s.tool == "online" {
		if !s.service.Valid {
			return nil
		}
		model := strings.ToLower(strings.TrimSpace(s.model.String))
		rules := b.rules[priceSource{s.tool, s.service}]
		for i := range rules {
			if rules[i].model == model {
				return &rules[i].rates
			}
		}
		return nil
	}
	if b.subscriptions[s.tool] {
		return &subscriptionRates
	}
	rules := b.rules[priceSource{tool: s.tool}]
	if len(rules) == 0 {
		return nil
	}
	model := strings.TrimSpace(s.model.String)
	bare := model[strings.LastIndexByte(model, '/')+1:]
	names := [4]string{model, bare, strings.TrimSpace(bracketSuffix.ReplaceAllString(model, "")), strings.TrimSpace(bracketSuffix.ReplaceAllString(bare, ""))}
	var best *priceRule
	for i := range rules {
		rule := &rules[i]
		if best != nil && rule.specificity <= best.specificity {
			continue
		}
		for _, name := range names {
			if name != "" && ((rule.pattern != nil && rule.pattern.MatchString(name)) ||
				(rule.pattern == nil && strings.EqualFold(rule.model, name))) {
				best = rule
				break
			}
		}
	}
	if best == nil {
		return nil
	}
	return &best.rates
}

// TokenBucket is one aggregate of persisted tokens at a single model source.
type TokenBucket struct {
	Tool                              string
	ModelService, Model               sql.NullString
	InputTokens, OutputTokens         float64
	CacheReadTokens, CacheWriteTokens float64
}

// EstimateCosts prices token buckets in first-usage order at the current prices.
// A nil result means no price applied. A priced subscription contributes zero USD.
func EstimateCosts(ctx context.Context, db *sql.DB, buckets []TokenBucket) (map[string]float64, error) {
	if len(buckets) == 0 {
		return nil, nil
	}
	book, err := (service{db: db}).listPrices(ctx)
	if err != nil {
		return nil, err
	}
	resolver := newPriceResolver(book)
	var total tokenCost
	for _, bucket := range buckets {
		src := source{tool: bucket.Tool, service: bucket.ModelService, model: bucket.Model}
		resolved := resolver.price(src)
		total.add(tokens{Input: bucket.InputTokens, Output: bucket.OutputTokens,
			CacheRead: bucket.CacheReadTokens, CacheWrite: bucket.CacheWriteTokens}, resolved.rates)
	}
	total.Cost.round()
	return total.Cost, nil
}

type resolvedPrice struct {
	rates *rates
	label string
}

type priceResolver struct {
	book     priceBook
	bySource map[source]resolvedPrice
	byLabel  map[string]*rates
}

func newPriceResolver(book priceBook) priceResolver {
	return priceResolver{book: book, bySource: make(map[source]resolvedPrice), byLabel: make(map[string]*rates)}
}

func (r priceResolver) price(src source) resolvedPrice {
	if found, ok := r.bySource[src]; ok {
		return found
	}
	label := src.label()
	price, seen := r.byLabel[label]
	if !seen {
		price = r.book.price(src)
		r.byLabel[label] = price
	}
	if src.model.String == "" {
		label = ""
	}
	resolved := resolvedPrice{rates: price, label: label}
	r.bySource[src] = resolved
	return resolved
}

type costs map[string]float64

type tokens struct {
	Input      float64 `json:"inputTokens"`
	Output     float64 `json:"outputTokens"`
	CacheRead  float64 `json:"cacheReadTokens"`
	CacheWrite float64 `json:"cacheWriteTokens"`
}

func (r rates) cost(t tokens) float64 {
	return (t.Input*r.input + t.Output*r.output + t.CacheRead*r.cacheRead + t.CacheWrite*r.cacheWrite) / 1e6
}

func roundCost(cost float64) float64 { return math.Round(cost*1e6) / 1e6 }

func (c costs) round() {
	for currency, amount := range c {
		c[currency] = roundCost(amount)
	}
}
