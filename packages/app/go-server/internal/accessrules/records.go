package accessrules

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/repoinput"
)

type recordOption struct {
	ID          string  `json:"id"`
	Label       string  `json:"label"`
	Description *string `json:"description,omitempty"`
}

func pageValue(r *http.Request, key string, fallback, max int64) (int64, error) {
	query := r.URL.Query()
	if !query.Has(key) {
		return fallback, nil
	}
	value, err := strconv.ParseFloat(strings.TrimSpace(query.Get(key)), 64)
	if err != nil || math.Trunc(value) != value || value < 1 || value > float64(repoinput.MaxSafeInteger) || max != 0 && value > float64(max) {
		return 0, bad(key, "Expected a valid page or page size.")
	}
	return int64(value), nil
}

func (h *handler) records(w http.ResponseWriter, r request) error {
	page, err := pageValue(r.Request, "page", 1, 0)
	if err != nil {
		return err
	}
	size, err := pageValue(r.Request, "pageSize", 20, 100)
	if err != nil {
		return err
	}
	items, total, err := h.recordsPage(r.Context(), r.PathValue("collection"), page, size)
	if err != nil {
		return err
	}
	return respond(w, http.StatusOK, items, map[string]int64{"page": page, "pageSize": size, "total": total})
}

func (h *handler) recordsPage(ctx context.Context, name string, page, size int64) ([]recordOption, int64, error) {
	if !h.authz.IsRuleCollection(name) {
		return nil, 0, fault(apierror.NotFoundStatus, "COLLECTION_NOT_FOUND", fmt.Sprintf("Collection %s was not found.", name))
	}
	catalog, err := h.authz.RecordCollections(ctx)
	if err != nil {
		return nil, 0, err
	}
	target, exists := catalog.Lookup(name)
	if !exists {
		return nil, 0, fault(apierror.NotFoundStatus, "COLLECTION_NOT_FOUND", fmt.Sprintf("Collection %s was not found.", name))
	}
	data := make([]recordOption, 0)
	if len(target.Fields) == 0 {
		return data, 0, nil
	}
	idField := "id"
	if _, exists := target.Fields[idField]; !exists {
		if len(target.PrimaryKey) != 0 {
			idField = target.PrimaryKey[0]
		} else {
			idField = slices.Sorted(maps.Keys(target.Fields))[0]
		}
	}
	labelField := idField
	for _, label := range []string{"title", "name", "orderNumber", "username", "email"} {
		if _, exists := target.Fields[label]; exists {
			labelField = label
			break
		}
	}
	fields := []string{idField}
	if idField != labelField {
		fields = append(fields, labelField)
	}
	txOptions := &sql.TxOptions{ReadOnly: !database.IsOracle(h.db)}
	if database.IsPostgres(h.db) {
		txOptions.Isolation = sql.LevelRepeatableRead
	}
	tx, err := h.db.BeginTx(ctx, txOptions)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	count, err := target.ExecuteTx(ctx, tx, repoinput.Request{Action: repoinput.Count}, collection.MutationScope{})
	if err != nil {
		return nil, 0, err
	}
	total, ok := count.Data.(int64)
	if !ok {
		return nil, 0, fmt.Errorf("unexpected count type for collection %q: %T", name, count.Data)
	}
	if total > 0 && page-1 <= (total-1)/size {
		order := []any{repoinput.Object{"kind": "field", "path": []string{idField}, "direction": "asc"}}
		for _, field := range target.PrimaryKey {
			if field != idField {
				order = append(order, repoinput.Object{"kind": "field", "path": []string{field}, "direction": "asc"})
			}
		}
		req, err := repoinput.Normalize(repoinput.FindMany, repoinput.Object{
			"select": repoinput.Object{"kind": "select", "version": 1, "root": repoinput.Object{"kind": "selection", "fields": fields}},
			"sort":   repoinput.Object{"kind": "sort", "version": 1, "items": order},
			"limit":  size, "offset": (page - 1) * size,
		}, target.Input(), nil)
		if err != nil {
			return nil, 0, err
		}
		result, err := target.ExecuteTx(ctx, tx, req, collection.MutationScope{})
		if err != nil {
			return nil, 0, err
		}
		rows, ok := result.Data.([]repoinput.Object)
		if !ok {
			return nil, 0, fmt.Errorf("unexpected result type for collection %q: %T", name, result.Data)
		}
		for _, row := range rows {
			item := recordOption{ID: recordText(row[idField]), Label: recordText(row[labelField])}
			if labelField != idField {
				item.Description = &item.ID
			}
			data = append(data, item)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return data, total, nil
}

func recordText(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case time.Time:
		return v.UTC().Format("2006-01-02T15:04:05.000Z")
	case int, int32, int64, float64, float32, uint64, bool:
		return fmt.Sprint(v)
	default:
		return ""
	}
}
