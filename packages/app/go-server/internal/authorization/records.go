package authorization

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"

	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/repoinput"
)

// RecordPolicy authorizes one operation on a registered collection. For read,
// update and delete, constrain the database query by All or IDs. The policy
// grants no related-collection access.
type RecordPolicy struct {
	Type       string   `json:"type"`
	Collection string   `json:"collection"`
	Operation  string   `json:"operation"`
	All        bool     `json:"all"`
	IDs        []string `json:"ids,omitempty"`
}

func (p RecordPolicy) Allows(id string) bool {
	return id != "" && (p.All || slices.Contains(p.IDs, id))
}

type selection struct {
	Type   string          `json:"type"`
	IDs    []string        `json:"ids"`
	Key    string          `json:"key"`
	Params json.RawMessage `json:"params"`
}

func parseSelection(raw json.RawMessage, shorthand bool) (selection, bool) {
	if shorthand && len(raw) > 0 && raw[0] == '"' {
		var key string
		if err := json.Unmarshal(raw, &key); err != nil {
			return selection{}, false
		}
		if key == "" {
			return selection{}, true
		}
		return selection{Type: "recordAccess", Key: key}, true
	}
	var s selection
	if err := json.Unmarshal(raw, &s); err != nil {
		return s, false
	}
	switch s.Type {
	case "all":
		return s, true
	case "records":
		return s, s.IDs != nil && !slices.Contains(s.IDs, "")
	case "recordAccess":
		return s, s.Key != ""
	default:
		return s, false
	}
}

type recordSet struct {
	all        bool
	ids        map[string]struct{}
	configured bool
}

// RecordScopeKey returns the declared slot name used by scoped grants and rules.
func (a ActionOptions) RecordScopeKey() string {
	if a.ScopeKey != "" {
		return a.ScopeKey
	}
	return a.Collection
}

// RecordScopes returns the declared slots, including the implicit slot of a single-collection action.
func (a ActionOptions) RecordScopes() []DataScope {
	if a.Collection == "" {
		return a.DataScopes
	}
	return []DataScope{{Key: a.RecordScopeKey(), Collection: a.Collection, Operation: a.Operation, RecordAccess: a.RecordAccess}}
}

// RecordScope resolves a rule's slot on a canonical action that operates on existing rows.
func (s *Service) RecordScope(check Check, scopeKey string) (ActionOptions, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	options := s.actions[check]
	for _, scope := range options.RecordScopes() {
		if scope.Key == scopeKey && scope.Operation != "create" {
			options.Collection, options.Operation, options.ScopeKey = scope.Collection, scope.Operation, scope.Key
			options.RecordAccess, options.DataScopes = scope.RecordAccess, nil
			return cloneOptions(options), true
		}
	}
	return ActionOptions{}, false
}

// IsRuleCollection reports whether a managed collection is bound for authorization.
func (s *Service) IsRuleCollection(name string) bool {
	if name == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for check, options := range s.actions {
		if (check.Resource.Type == "resource" || check.Resource.Type == "composite") && slices.ContainsFunc(options.RecordScopes(), func(scope DataScope) bool { return scope.Collection == name }) {
			return true
		}
	}
	return false
}

// RecordCollections loads the managed metadata used to resolve database rules.
func (s *Service) RecordCollections(ctx context.Context) (*collection.Catalog, error) {
	dialect := "sqlite"
	if database.IsPostgres(s.db) {
		dialect = "postgres"
	} else if database.IsMySQL(s.db) {
		dialect = "mysql"
	} else if database.IsOracle(s.db) {
		dialect = "oracle"
	}
	return collection.LoadDialect(ctx, s.db, dialect, "")
}

// RegisteredRecordSelectors lists the installed record access extensions.
func (s *Service) RegisteredRecordSelectors() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.selectorOrder)
}

func (s *Service) RecordSelectorTitle(key string) Label {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.recordSelectors[key].title
}

func (selector registeredSelector) appliesTo(name string) bool {
	return selector.collections == nil || slices.Contains(selector.collections, name)
}

// ValidateRecordAccess checks a persisted selection against the live collection.
func (s *Service) ValidateRecordAccess(target *collection.Collection, key string, params json.RawMessage) error {
	switch key {
	case "allRecords":
		return nil
	case "users.self", "users.myDepartment", "users.nonProtected":
		if target.Name == "user" {
			return nil
		}
	case "recordsIOwn", "recordsICreated", "customFilter":
		_, _, err := builtinRecordFilter(Principal{Type: UserPrincipal, ID: "validation"}, target, key, params)
		return err
	default:
		s.mu.RLock()
		selector, registered := s.recordSelectors[key]
		s.mu.RUnlock()
		if registered && selector.appliesTo(target.Name) {
			fields := selector.requiredFields
			if len(fields) == 0 && (key == "department.myDepartment" || key == "department.myDepartmentAndBelow") {
				fields = []string{"departmentId"}
			}
			for _, field := range fields {
				if _, found := target.Fields[field]; !found {
					return fmt.Errorf("collection %s lacks the %s field", target.Name, field)
				}
			}
			return nil
		}
	}
	return fmt.Errorf("record access %s does not apply to collection %s", key, target.Name)
}

func condition(field, operator string, value any) repoinput.Object {
	node := repoinput.Object{"kind": "condition", "path": []string{field}, "operator": operator}
	if value != nil {
		node["value"] = value
	}
	return node
}

func filterGroup(items ...any) repoinput.Object {
	return repoinput.Object{"kind": "group", "logic": "and", "items": items}
}

func builtinRecordFilter(principal Principal, target *collection.Collection, key string, params json.RawMessage) (repoinput.Object, bool, error) {
	var node repoinput.Object
	switch key {
	case "recordsIOwn", "recordsICreated":
		var input struct {
			Field *string `json:"field"`
		}
		if len(params) != 0 && json.Unmarshal(params, &input) != nil {
			return nil, false, errors.New("invalid record access field")
		}
		field := "ownerId"
		if key == "recordsICreated" {
			field = "createdById"
		}
		if input.Field != nil {
			field = *input.Field
		}
		node = condition(field, "$eq", principal.ID)
	case "customFilter":
		var input struct {
			Filter any `json:"filter"`
		}
		if json.Unmarshal(params, &input) != nil || input.Filter == nil {
			return nil, false, errors.New("Custom Filter requires configured conditions")
		}
		if all, ok := input.Filter.(bool); ok {
			return nil, all, nil
		}
		var err error
		node, err = RecordFilterRoot(target, input.Filter)
		if err != nil {
			return nil, false, err
		}
	case "users.nonProtected":
		node = filterGroup(condition("isProtected", "$isFalsy", nil), condition("level", "$ne", "executive"))
	}
	return normalizedRecordFilter(target, node)
}

// RecordFilterRoot checks a decoded record selector before repository normalization.
func RecordFilterRoot(target *collection.Collection, input any) (repoinput.Object, error) {
	node, _ := input.(map[string]any)
	if node["kind"] == "filter" {
		bound, hasCollection := node["collection"]
		if node["version"] != float64(1) || hasCollection && bound != target.Name {
			return nil, errors.New("invalid Custom Filter collection or version")
		}
		node, _ = node["root"].(map[string]any)
		if node["kind"] != "group" {
			return nil, errors.New("invalid Custom Filter root")
		}
	}
	nodes := 0
	if !validRecordFilter(node, 0, &nodes) {
		return nil, errors.New("invalid Custom Filter conditions")
	}
	if node["kind"] != "group" {
		node = filterGroup(node)
	}
	return node, nil
}

func normalizedRecordFilter(target *collection.Collection, node repoinput.Object) (repoinput.Object, bool, error) {
	if node["kind"] != "group" {
		node = filterGroup(node)
	}
	filter, err := repoinput.NormalizeFilter(repoinput.Object{"kind": "filter", "version": 1, "root": node}, target.Input(), nil)
	return filter, false, err
}

func validRecordFilter(node repoinput.Object, depth int, nodes *int) bool {
	(*nodes)++
	if depth > 32 || *nodes > 1000 {
		return false
	}
	switch node["kind"] {
	case "group":
		items, ok := node["items"].([]any)
		if !ok {
			return false
		}
		for _, item := range items {
			child, ok := item.(map[string]any)
			if !ok || !validRecordFilter(child, depth+1, nodes) {
				return false
			}
		}
		return true
	case "condition":
		path, ok := node["path"].([]any)
		if !ok || len(path) != 1 || node["jsonPath"] != nil {
			return false
		}
		switch node["operator"] {
		case "$in":
			values, ok := node["value"].([]any)
			if !ok {
				return false
			}
			for _, value := range values {
				switch v := value.(type) {
				case string:
				case float64:
					if math.Abs(v) > float64(repoinput.MaxSafeInteger) || math.Trunc(v) != v {
						return false
					}
				default:
					return false
				}
			}
			return true
		case "$includes", "$notIncludes", "$startsWith", "$endsWith", "$eq", "$ne", "$gt", "$gte", "$lt", "$lte", "$empty", "$notEmpty", "$dateOn", "$dateNotOn", "$dateBefore", "$dateAfter", "$dateNotBefore", "$dateNotAfter", "$dateBetween", "$isTruly", "$isFalsy":
			return true
		}
	}
	return false
}

func (p *Permissions) builtinRecordIDs(ctx context.Context, name, key string, params json.RawMessage) (recordSet, error) {
	catalog, err := p.service.RecordCollections(ctx)
	if err != nil {
		return recordSet{}, err
	}
	target, exists := catalog.Lookup(name)
	if !exists || len(target.PrimaryKey) != 1 {
		return recordSet{}, fmt.Errorf("record access requires a collection with one primary key: %s", name)
	}
	var filter repoinput.Object
	var all bool
	if key == "users.myDepartment" {
		var department sql.NullString
		err = p.service.db.QueryRowContext(ctx, `SELECT "department_id" FROM "user" WHERE "id" = ?`, p.principal.ID).Scan(&department)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (!department.Valid || department.String == "") {
			return recordSet{}, nil
		}
		if err != nil {
			return recordSet{}, err
		}
		filter, all, err = normalizedRecordFilter(target, condition("departmentId", "$eq", department.String))
	} else {
		filter, all, err = builtinRecordFilter(p.principal, target, key, params)
	}
	if err != nil || all || filter == nil {
		return recordSet{all: all}, err
	}
	primary := target.PrimaryKey[0]
	req, err := repoinput.Normalize(repoinput.FindMany, repoinput.Object{
		"select": repoinput.Object{"version": 1, "kind": "select", "root": repoinput.Object{"kind": "selection", "fields": []string{primary}}},
	}, target.Input(), nil)
	if err != nil {
		return recordSet{}, err
	}
	req.Filter = filter
	result := recordSet{ids: make(map[string]struct{})}
	err = target.Stream(ctx, req, func(row repoinput.Object) error {
		if value := row[primary]; value != nil {
			if id := fmt.Sprint(value); id != "" {
				result.ids[id] = struct{}{}
			}
		}
		return nil
	})
	return result, err
}

func (p *Permissions) selectRecords(ctx context.Context, s selection, scope DataScope, positive bool) (result recordSet, err error) {
	collection := scope.Collection
	defer func() {
		result.configured = s.Type != "" && err == nil
	}()
	switch s.Type {
	case "":
		return recordSet{}, nil
	case "all":
		return recordSet{all: true}, nil
	case "records":
		return recordSet{ids: recordIDs(s.IDs)}, nil
	case "recordAccess":
		if s.Key == "allRecords" {
			return recordSet{all: true}, nil
		}
		personless := positive && p.credential != nil && p.credential.Personless
		switch s.Key {
		case "users.self", "users.myDepartment", "users.nonProtected":
			if collection != "user" {
				break
			}
			if personless && s.Key != "users.nonProtected" {
				s.Type = ""
				return recordSet{}, nil
			}
			if s.Key == "users.self" {
				return recordSet{ids: recordIDs([]string{p.principal.ID})}, nil
			}
			return p.builtinRecordIDs(ctx, collection, s.Key, s.Params)
		case "recordsIOwn", "recordsICreated", "customFilter":
			if personless && s.Key != "customFilter" {
				s.Type = ""
				return recordSet{}, nil
			}
			return p.builtinRecordIDs(ctx, collection, s.Key, s.Params)
		}
		p.service.mu.RLock()
		selector, found := p.service.recordSelectors[s.Key]
		p.service.mu.RUnlock()
		if found && selector.appliesTo(collection) {
			if personless && selector.personal {
				s.Type = ""
				return recordSet{}, nil
			}
			limit, err := selector.resolve(ctx, p.principal, scope, s.Params)
			if err != nil {
				return recordSet{}, err
			}
			return recordSetFromLimit(limit)
		}
	}
	return recordSet{}, errors.New("unsupported authorization record selector")
}

// RelationFilter returns a predicate on the related collection, or a boolean scope.
func (p *Permissions) RelationFilter(ctx context.Context, target *collection.Collection, operation, key string, params json.RawMessage) (any, error) {
	switch key {
	case "recordsIOwn", "recordsICreated", "customFilter", "users.nonProtected":
		if (key == "recordsIOwn" || key == "recordsICreated") && p.credential != nil && p.credential.Personless {
			return false, nil
		}
		filter, all, err := builtinRecordFilter(p.principal, target, key, params)
		if err != nil || filter == nil {
			return all, err
		}
		return filter, nil
	}
	scope := DataScope{Collection: target.Name, Operation: operation}
	set, err := p.selectRecords(ctx, selection{Type: "recordAccess", Key: key, Params: params}, scope, true)
	if err != nil || set.all || len(set.ids) == 0 {
		return set.all, err
	}
	if len(target.PrimaryKey) != 1 {
		return nil, errors.New("relation record access requires a single primary key")
	}
	ids := make([]any, 0, len(set.ids))
	for _, id := range slices.Sorted(maps.Keys(set.ids)) {
		ids = append(ids, id)
	}
	filter, _, err := normalizedRecordFilter(target, condition(target.PrimaryKey[0], "$in", ids))
	return filter, err
}

func recordSetFromLimit(limit RecordLimit) (recordSet, error) {
	if limit.All && len(limit.IDs) != 0 || slices.Contains(limit.IDs, "") {
		return recordSet{}, errors.New("invalid authorization record limit")
	}
	if limit.All {
		return recordSet{all: true}, nil
	}
	return recordSet{ids: recordIDs(limit.IDs)}, nil
}

func recordIDs(values []string) map[string]struct{} {
	ids := make(map[string]struct{}, len(values))
	for _, id := range values {
		ids[id] = struct{}{}
	}
	return ids
}

func (s recordSet) union(other recordSet) recordSet {
	if s.all || other.all {
		return recordSet{all: true, configured: true}
	}
	s.configured = s.configured || other.configured
	if len(s.ids) == 0 {
		s.ids = other.ids
		return s
	}
	for id := range other.ids {
		s.ids[id] = struct{}{}
	}
	return s
}

func (s recordSet) intersect(other recordSet) recordSet {
	if s.all {
		other.configured = s.configured
		return other
	}
	if other.all {
		return s
	}
	for id := range s.ids {
		if _, ok := other.ids[id]; !ok {
			delete(s.ids, id)
		}
	}
	return s
}

func (p *Permissions) resolvePolicy(ctx context.Context, check Check, scope DataScope, entry ActionOptions, grants []resolvedGrant, contributions *[]Reason) (*RecordPolicy, error) {
	policy := RecordPolicy{Type: "resource", Collection: scope.Collection, Operation: scope.Operation}
	var allowed recordSet
	if p.unrestricted || scope.Operation == "create" {
		allowed.all = true
	} else {
		for _, grant := range grants {
			selections, _ := grantSelections(grant.policy, check, entry)
			selected, explicit := selections[scope.Key]
			if !explicit && scope.DefaultValue != "" {
				selected = selection{Type: "recordAccess", Key: scope.DefaultValue}
			}
			set, err := p.selectRecords(ctx, selected, scope, true)
			if err != nil {
				return nil, err
			}
			allowed = allowed.union(set)
		}
		expand, restrictions, err := p.recordRules(ctx, check, scope, contributions)
		if err != nil {
			return nil, err
		}
		allowed = allowed.union(expand).intersect(restrictions)
		if !allowed.configured {
			return nil, nil
		}
	}
	if credential := p.credential; credential != nil {
		var limit RecordLimit
		var err error
		if credential.RecordsBySlot != nil {
			limit, err = credential.RecordsBySlot(check, scope.Key, scope.Collection)
		} else {
			limit, err = credential.Records(check, scope.Collection)
		}
		if err != nil {
			return nil, err
		}
		credentialRecords, err := recordSetFromLimit(limit)
		if err != nil {
			return nil, err
		}
		if scope.Operation == "create" && !credentialRecords.all {
			return nil, nil
		}
		allowed = allowed.intersect(credentialRecords)
		if !allowed.all && len(allowed.ids) == 0 {
			return nil, nil
		}
	}
	policy.All = allowed.all
	if !policy.All {
		policy.IDs = make([]string, 0, len(allowed.ids))
		for id := range allowed.ids {
			policy.IDs = append(policy.IDs, id)
		}
		slices.Sort(policy.IDs)
	}
	return &policy, nil
}

type ruleAction struct {
	Action    string          `json:"action"`
	ScopeKey  string          `json:"scopeKey"`
	Selection json.RawMessage `json:"selection"`
}

func (p *Permissions) recordRules(ctx context.Context, check Check, action DataScope, contributions *[]Reason) (recordSet, recordSet, error) {
	// Rules can target the resource's bound slot or the underlying collection.
	var defaults, sharing, restrictions, details, order string
	mySQL := database.IsMySQL(p.service.db)
	resourceType, resourceID := `"resource_type"`, `"resource_id"`
	if mySQL {
		resourceType, resourceID = `CAST("resource_type" AS BINARY)`, `CAST("resource_id" AS BINARY)`
	}
	if contributions != nil {
		defaults = `, 'default-access' AS plugin, r."key" AS rule_key, CAST(NULL AS text) AS title`
		if mySQL {
			defaults = `, 'default-access' AS plugin, r."key" AS rule_key, CAST(NULL AS CHAR) AS title`
		} else if database.IsOracle(p.service.db) {
			defaults = `, 'default-access' AS plugin, r."key" AS rule_key, CAST(NULL AS VARCHAR2(4000)) AS title`
		}
		sharing = `, 'sharing-rules', r."key", r."title"`
		restrictions = `, 'restriction-rules', r."key", r."title"`
		details = `, plugin, rule_key, title`
		order = ` ORDER BY CASE WHEN "resource_type" = 'database.collection' THEN 0 ELSE 1 END,
			CASE plugin WHEN 'default-access' THEN 1 WHEN 'sharing-rules' THEN 2 ELSE 3 END, rule_key`
	}
	rows, err := p.service.db.QueryContext(ctx, subjectCTE(p.service.db)+`, rules AS (
		SELECT r."resource_type", r."resource_id", r."actions", 0 AS restrict_rule`+defaults+`
		FROM "authorization_default_access_rules" r
		UNION ALL
		SELECT r."resource_type", r."resource_id", r."actions", 0`+sharing+`
		FROM "authorization_sharing_rules" r WHERE EXISTS (
			SELECT 1 FROM "authorization_sharing_rule_assignments" a
			`+subjectJoin(p.service.db)+`
			WHERE a."sharing_rule_id" = r."id")
		UNION ALL
		SELECT r."resource_type", r."resource_id", r."actions", 1`+restrictions+`
		FROM "authorization_restriction_rules" r WHERE EXISTS (
			SELECT 1 FROM "authorization_restriction_rule_assignments" a
			`+subjectJoin(p.service.db)+`
			WHERE a."restriction_rule_id" = r."id")
	) SELECT "resource_type", "actions", restrict_rule`+details+` FROM rules
	WHERE (`+resourceType+` = ? AND `+resourceID+` IN (?, '*')) OR (`+resourceType+` = 'database.collection' AND `+resourceID+` IN (?, '*'))`+order,
		p.subjects, check.Resource.Type, check.Resource.ID, action.Collection)
	if err != nil {
		return recordSet{}, recordSet{}, fmt.Errorf("read authorization record rules: %w", err)
	}
	defer rows.Close()
	type applicableRule struct {
		selection selection
		restrict  bool
		reason    Reason
	}
	var applicable []applicableRule
	for rows.Next() {
		var kind, raw, plugin, key string
		var title sql.NullString
		var restrict bool
		columns := []any{&kind, &raw, &restrict}
		if contributions != nil {
			columns = append(columns, &plugin, &key, &title)
		}
		if err := rows.Scan(columns...); err != nil {
			return recordSet{}, recordSet{}, err
		}
		wantedAction, wantedScope := check.Action, action.Key
		if kind == "database.collection" {
			wantedAction, wantedScope = action.Operation, ""
		}
		entries, err := decodeArray[ruleAction](raw)
		if err != nil {
			return recordSet{}, recordSet{}, err
		}
		for _, entry := range entries {
			if entry.Action != wantedAction || entry.ScopeKey != wantedScope {
				continue
			}
			s, ok := parseSelection(entry.Selection, false)
			if !ok {
				return recordSet{}, recordSet{}, errors.New("invalid authorization record rule selector")
			}
			rule := applicableRule{selection: s, restrict: restrict}
			if contributions != nil {
				source := map[string]any{"plugin": plugin, "id": key}
				if title.Valid && title.String != "null" && json.Valid([]byte(title.String)) {
					source["title"] = json.RawMessage(title.String)
				}
				code := "SELECTION_EXPANDED"
				if restrict {
					code = "SELECTION_RESTRICTED"
				}
				rule.reason = Reason{Code: code, Message: plugin + ":" + key, Plugin: "database", Details: map[string]any{"source": source, "selection": entry.Selection}}
			}
			applicable = append(applicable, rule)
			break
		}
	}
	if err := rows.Err(); err != nil {
		return recordSet{}, recordSet{}, err
	}
	if err := rows.Close(); err != nil {
		return recordSet{}, recordSet{}, err
	}
	var expanded recordSet
	restricted := recordSet{all: true}
	for _, rule := range applicable {
		set, err := p.selectRecords(ctx, rule.selection, action, !rule.restrict)
		if err != nil {
			return recordSet{}, recordSet{}, err
		}
		if contributions != nil && set.configured {
			*contributions = append(*contributions, rule.reason)
		}
		if rule.restrict {
			restricted = restricted.intersect(set)
		} else {
			expanded = expanded.union(set)
		}
	}
	return expanded, restricted, nil
}
