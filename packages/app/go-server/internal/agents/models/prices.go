package models

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
)

type priceValues struct {
	InputPerM      float64 `json:"inputPerM"`
	OutputPerM     float64 `json:"outputPerM"`
	CacheReadPerM  float64 `json:"cacheReadPerM"`
	CacheWritePerM float64 `json:"cacheWritePerM"`
	Currency       string  `json:"currency"`
	Note           *string `json:"note"`
}

type price struct {
	ID           string  `json:"id"`
	Tool         string  `json:"tool"`
	ModelService *string `json:"modelService"`
	Model        string  `json:"model"`
	priceValues
	UpdatedAt string `json:"updatedAt"`
}

type priceInput struct {
	Tool           string            `json:"tool"`
	ModelService   optional[string]  `json:"modelService"`
	Model          string            `json:"model"`
	InputPerM      *float64          `json:"inputPerM"`
	OutputPerM     *float64          `json:"outputPerM"`
	CacheReadPerM  optional[float64] `json:"cacheReadPerM"`
	CacheWritePerM optional[float64] `json:"cacheWritePerM"`
	Currency       optional[string]  `json:"currency"`
	Note           *string           `json:"note"`
}

type seenModel struct {
	Tool  string `json:"tool"`
	Model string `json:"model"`
}

type pricedModel struct {
	ModelService  string  `json:"modelService"`
	ServiceTitle  *string `json:"serviceTitle"`
	ServiceStatus string  `json:"serviceStatus"`
	Model         string  `json:"model"`
	Kind          string  `json:"kind"`
}

type priceBook struct {
	Items         []price       `json:"items"`
	Subscriptions []string      `json:"subscriptions"`
	Seen          []seenModel   `json:"seen"`
	Online        []pricedModel `json:"online"`
	Revision      string        `json:"revision"`
}

func priceKey(p price) [3]string {
	service := ""
	if p.ModelService != nil {
		service = *p.ModelService
	}
	return [3]string{p.Tool, service, strings.ToLower(strings.TrimSpace(p.Model))}
}

func instant(value string) string {
	if t, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return t.UTC().Format("2006-01-02T15:04:05.000Z")
	}
	return value
}

func readPriceBook(ctx context.Context, db store) (priceBook, error) {
	book := priceBook{Items: []price{}, Subscriptions: []string{}, Seen: []seenModel{}, Online: []pricedModel{}}
	rows, err := db.QueryContext(ctx, `SELECT "id", "tool", "model_service", "model", "input_per_m", "output_per_m", "cache_read_per_m", "cache_write_per_m", "currency", "note", "updated_at" FROM "ag_model_prices" ORDER BY "tool", "model", "model_service", "id"`)
	if err != nil {
		return book, err
	}
	for rows.Next() {
		var p price
		if err := rows.Scan(&p.ID, &p.Tool, &p.ModelService, &p.Model, &p.InputPerM, &p.OutputPerM, &p.CacheReadPerM, &p.CacheWritePerM, &p.Currency, &p.Note, &p.UpdatedAt); err != nil {
			rows.Close()
			return book, err
		}
		p.UpdatedAt = instant(p.UpdatedAt)
		book.Items = append(book.Items, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return book, err
	}
	rows.Close()
	subscriptions, err := db.QueryContext(ctx, `SELECT "tool" FROM "ag_tool_subscriptions" ORDER BY "tool"`)
	if err != nil {
		return book, err
	}
	defer subscriptions.Close()
	for subscriptions.Next() {
		var tool string
		if err := subscriptions.Scan(&tool); err != nil {
			return book, err
		}
		book.Subscriptions = append(book.Subscriptions, tool)
	}
	if err := subscriptions.Err(); err != nil {
		return book, err
	}
	book.Revision = priceRevision(book)
	return book, nil
}

func compactJSON(v any) string {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(v)
	return strings.TrimSuffix(buf.String(), "\n")
}

func priceRevision(book priceBook) string {
	rows := make([]string, 0, len(book.Items))
	for _, p := range book.Items {
		key := priceKey(p)
		note := ""
		if p.Note != nil {
			note = *p.Note
		}
		rows = append(rows, compactJSON([]any{key[0], key[1], key[2], p.InputPerM, p.OutputPerM, p.CacheReadPerM, p.CacheWritePerM, p.Currency, note}))
	}
	slices.Sort(rows)
	subscriptions := slices.Clone(book.Subscriptions)
	slices.Sort(subscriptions)
	digest := sha256.Sum256([]byte(compactJSON([]any{rows, subscriptions})))
	return hex.EncodeToString(digest[:16])
}

func enrichPrices(ctx context.Context, db store, book *priceBook) error {
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT "tool", "model" FROM "ag_run_usage" WHERE "tool" <> 'online' AND LENGTH("model") > 0 ORDER BY "tool", "model"`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var model seenModel
		if err := rows.Scan(&model.Tool, &model.Model); err != nil {
			rows.Close()
			return err
		}
		book.Seen = append(book.Seen, model)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	services, err := allServices(ctx, db)
	if err != nil {
		return err
	}
	type serviceDetails struct {
		title  *string
		status string
		order  int
	}
	byName := make(map[string]serviceDetails, len(services))
	seen := map[[2]string]int{}
	for order, service := range services {
		status := "disabled"
		if service.Enabled {
			status = "enabled"
		}
		byName[service.Name] = serviceDetails{new(service.Title), status, order}
		for _, model := range service.Models {
			key := [2]string{service.Name, strings.ToLower(strings.TrimSpace(model.Value))}
			item := pricedModel{service.Name, new(service.Title), status, model.Value, model.Kind}
			if old, exists := seen[key]; exists {
				book.Online[old] = item
			} else {
				seen[key] = len(book.Online)
				book.Online = append(book.Online, item)
			}
		}
	}
	add := func(service, model, kind string) {
		key := [2]string{service, strings.ToLower(strings.TrimSpace(model))}
		if service == "" || model == "" {
			return
		}
		if _, found := seen[key]; found {
			return
		}
		seen[key] = len(book.Online)
		details, found := byName[service]
		if !found {
			details.status = "deleted"
		}
		book.Online = append(book.Online, pricedModel{service, details.title, details.status, model, kindOf(kind)})
	}
	used, err := db.QueryContext(ctx, `SELECT DISTINCT "model_service", "model", 'chat' FROM "ag_run_usage" WHERE "tool" = 'online' AND "model_service" IS NOT NULL AND "model" IS NOT NULL UNION ALL SELECT DISTINCT "model_service", "model", "purpose" FROM "ag_model_usage"`)
	if err != nil {
		return err
	}
	for used.Next() {
		var service, model, purpose string
		if err := used.Scan(&service, &model, &purpose); err != nil {
			used.Close()
			return err
		}
		add(service, model, purpose)
	}
	if err := used.Err(); err != nil {
		used.Close()
		return err
	}
	used.Close()
	for _, item := range book.Items {
		if item.Tool == "online" && item.ModelService != nil {
			add(*item.ModelService, item.Model, chat)
		}
	}
	order := map[string]int{"enabled": 0, "disabled": 1, "deleted": 2}
	slices.SortStableFunc(book.Online, func(a, b pricedModel) int {
		if diff := order[a.ServiceStatus] - order[b.ServiceStatus]; diff != 0 {
			return diff
		}
		if diff := byName[a.ModelService].order - byName[b.ModelService].order; diff != 0 {
			return diff
		}
		return strings.Compare(a.ModelService, b.ModelService)
	})
	return nil
}

func (m routes) getPrices(w http.ResponseWriter, r *http.Request, _ *authorization.Permissions) error {
	book, err := readPriceBook(r.Context(), m.h.DB)
	if err != nil {
		return err
	}
	if err := enrichPrices(r.Context(), m.h.DB, &book); err != nil {
		return err
	}
	return answer(w, http.StatusOK, book)
}

var currencyPattern = regexp.MustCompile(`^[A-Za-z]{3}$`)

func (in priceInput) checked() (price, error) {
	p := price{Tool: in.Tool, Model: strings.TrimSpace(in.Model), ModelService: trimmed(in.ModelService.Value)}
	if p.Model == "" || !limit(p.Model, 200) || p.Tool != "online" && !toolKnown(p.Tool) || (p.Tool == "online") != (p.ModelService != nil) || p.ModelService != nil && !checkedName(*p.ModelService) || in.ModelService.Value != nil && p.ModelService == nil {
		return p, invalid("A chat price names its model service and a coding tool’s names none.")
	}
	if in.InputPerM == nil || in.OutputPerM == nil || in.CacheReadPerM.Set && in.CacheReadPerM.Value == nil || in.CacheWritePerM.Set && in.CacheWritePerM.Value == nil {
		return p, invalid("Invalid token price.")
	}
	for _, amount := range []*float64{in.InputPerM, in.OutputPerM, in.CacheReadPerM.Value, in.CacheWritePerM.Value} {
		if amount != nil && (*amount < 0 || *amount > 1_000_000) {
			return p, invalid("Invalid token price.")
		}
	}
	p.InputPerM, p.OutputPerM = *in.InputPerM, *in.OutputPerM
	if in.CacheReadPerM.Value != nil {
		p.CacheReadPerM = *in.CacheReadPerM.Value
	}
	if in.CacheWritePerM.Value != nil {
		p.CacheWritePerM = *in.CacheWritePerM.Value
	}
	p.Currency = "USD"
	if in.Currency.Set {
		if in.Currency.Value == nil || !currencyPattern.MatchString(strings.TrimSpace(*in.Currency.Value)) {
			return p, invalid("Invalid currency code.")
		}
		p.Currency = strings.ToUpper(strings.TrimSpace(*in.Currency.Value))
	}
	p.Note = trimmed(in.Note)
	if p.Note != nil && !limit(*p.Note, 500) {
		return p, invalid("The price note is too long.")
	}
	return p, nil
}

func (m routes) putPrices(w http.ResponseWriter, r *http.Request, _ *authorization.Permissions) error {
	var in struct {
		Prices        []priceInput     `json:"prices"`
		Subscriptions []string         `json:"subscriptions"`
		Revision      optional[string] `json:"revision"`
	}
	if err := decode(w, r, &in); err != nil {
		return err
	}
	if in.Prices == nil || in.Subscriptions == nil || len(in.Prices) > 2000 || len(in.Subscriptions) > len(toolLabels) || in.Revision.Set && (in.Revision.Value == nil || *in.Revision.Value == "" || !limit(*in.Revision.Value, 128)) {
		return invalid("Invalid price book.")
	}
	inputs := make([]price, 0, len(in.Prices))
	seen := make(map[[3]string]bool, len(in.Prices))
	for _, item := range in.Prices {
		p, err := item.checked()
		if err != nil {
			return err
		}
		key := priceKey(p)
		if seen[key] {
			return invalid(fmt.Sprintf("The model %s is priced twice at one source.", p.Model))
		}
		seen[key] = true
		inputs = append(inputs, p)
	}
	wanted := map[string]bool{}
	for _, tool := range in.Subscriptions {
		if !toolKnown(tool) {
			return invalid("Invalid coding tool.")
		}
		wanted[tool] = true
	}
	ctx := r.Context()
	tx, err := m.h.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockSettings(ctx, m.h.DB, tx, "prices"); err != nil {
		return err
	}
	existing, err := readPriceBook(ctx, tx)
	if err != nil {
		return err
	}
	if in.Revision.Value != nil && *in.Revision.Value != existing.Revision {
		return modelAPIError(apierror.Aborted, "REVISION_CONFLICT", "Someone else changed the prices since you opened them. Reload them to see what changed, then make your change again.", nil)
	}
	before := make(map[[3]string]price, len(existing.Items))
	for _, p := range existing.Items {
		before[priceKey(p)] = p
	}
	stamp := now()
	for _, p := range inputs {
		if old, found := before[priceKey(p)]; found {
			if priceEqual(old.priceValues, p.priceValues) {
				continue
			}
			_, err = tx.ExecContext(ctx, `UPDATE "ag_model_prices" SET "input_per_m" = ?, "output_per_m" = ?, "cache_read_per_m" = ?, "cache_write_per_m" = ?, "currency" = ?, "note" = ?, "updated_at" = ? WHERE "id" = ?`, p.InputPerM, p.OutputPerM, p.CacheReadPerM, p.CacheWritePerM, p.Currency, p.Note, stamp, old.ID)
		} else {
			id, generateErr := nextID(m.h)
			if generateErr != nil {
				return generateErr
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO "ag_model_prices" ("id","tool","model_service","model","input_per_m","output_per_m","cache_read_per_m","cache_write_per_m","currency","note","created_at","updated_at") VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, id, p.Tool, p.ModelService, p.Model, p.InputPerM, p.OutputPerM, p.CacheReadPerM, p.CacheWritePerM, p.Currency, p.Note, stamp, stamp)
		}
		if err != nil {
			return err
		}
	}
	for _, p := range existing.Items {
		if !seen[priceKey(p)] {
			if _, err := tx.ExecContext(ctx, `DELETE FROM "ag_model_prices" WHERE "id" = ?`, p.ID); err != nil {
				return err
			}
		}
	}
	for _, tool := range existing.Subscriptions {
		if !wanted[tool] {
			if _, err := tx.ExecContext(ctx, `DELETE FROM "ag_tool_subscriptions" WHERE "tool" = ?`, tool); err != nil {
				return err
			}
		}
		delete(wanted, tool)
	}
	for tool := range wanted {
		if _, err := tx.ExecContext(ctx, `INSERT INTO "ag_tool_subscriptions" ("tool","created_at") VALUES (?,?)`, tool, stamp); err != nil {
			return err
		}
	}
	book, err := readPriceBook(ctx, tx)
	if err != nil {
		return err
	}
	if err := enrichPrices(ctx, tx, &book); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return answer(w, http.StatusOK, book)
}

func priceEqual(a, b priceValues) bool {
	equalNote := a.Note == nil && b.Note == nil || a.Note != nil && b.Note != nil && *a.Note == *b.Note
	a.Note, b.Note = nil, nil
	return a == b && equalNote
}
