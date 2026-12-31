package usage

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

type Group struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type SubjectFacts struct {
	Label   string
	Visible bool
	// InScope is membership in the subject kind's visibility bound when Scoped is true.
	InScope bool
	Group   *Group
}

type SubjectReporter struct {
	Private  bool
	Scoped   bool
	Describe func(ctx context.Context, userID string, ids []string) (map[string]SubjectFacts, error)
}

type subjectRef struct{ kind, id string }

type run struct {
	id, agent, kind, actor string
	owner                  string
	subject                subjectRef
	duration               float64
}

const usageScope = ` FROM "ag_run_usage" u JOIN "ag_runs" r ON r."id" = u."run_id"
	WHERE u."created_at" >= ? AND u."created_at" < ?`

func (s service) runScope(who caller, q query) (string, []any) {
	where := usageScope
	args := s.dateBounds(q)
	if !who.allRuns {
		where += ` AND (r."actor_user_id" = ? OR r."owner_user_id" = ?)`
		args = append(args, who.user, who.user)
	}
	for _, filter := range []struct{ column, value string }{
		{"agent_id", q.agentID}, {"agent_type", q.agentType}, {"actor_user_id", q.userID},
		{"subject_kind", q.kind}, {"subject_id", q.subject},
	} {
		if filter.value != "" {
			where += ` AND r."` + filter.column + `" = ?`
			args = append(args, filter.value)
		}
	}
	return where, args
}

func (s service) describeSubjects(ctx context.Context, who caller, scope string, args []any) (map[subjectRef]SubjectFacts, error) {
	if len(s.subjects) == 0 {
		return nil, nil
	}
	kinds := make([]string, 0, len(s.subjects))
	for kind, reporter := range s.subjects {
		if reporter.Describe != nil {
			kinds = append(kinds, kind)
		}
	}
	if len(kinds) == 0 {
		return nil, nil
	}
	slices.Sort(kinds)
	args = slices.Clone(args)
	for _, kind := range kinds {
		args = append(args, kind)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT r."subject_kind", r."subject_id"`+scope+
		` AND r."subject_kind" IN (`+strings.Repeat("?,", len(kinds)-1)+`?)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byKind := make(map[string][]string)
	for rows.Next() {
		var ref subjectRef
		if err := rows.Scan(&ref.kind, &ref.id); err != nil {
			return nil, err
		}
		byKind[ref.kind] = append(byKind[ref.kind], ref.id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	facts := make(map[subjectRef]SubjectFacts)
	for kind, ids := range byKind {
		found, err := s.subjects[kind].Describe(ctx, who.user, ids)
		if err != nil {
			return nil, err
		}
		for id, fact := range found {
			facts[subjectRef{kind, id}] = fact
		}
	}
	return facts, nil
}

// Reporting can count private runs for an all-runs reader. Their subject names and
// groups remain available only to the run actor or owner.
func (s service) subjectAccess(who caller, r run, facts map[subjectRef]SubjectFacts) (fact SubjectFacts, count, shown bool) {
	reporter := s.subjects[r.subject.kind]
	fact = facts[r.subject]
	if reporter.Describe == nil {
		fact = SubjectFacts{Label: r.subject.id, Visible: true, InScope: true}
	}
	involved := r.actor == who.user || r.owner == who.user
	private := r.subject.kind == "conversation" || reporter.Private
	bounded := reporter.Scoped && !private
	inside := !private && (!bounded || fact.InScope) || private && involved
	count = (involved || who.allRuns && (!bounded || fact.InScope)) && (bounded || fact.Visible)
	return fact, count, inside && fact.Visible
}

func (s service) usageGroups(ctx context.Context, who caller, q query) ([]Group, error) {
	result := []Group{}
	if len(s.subjects) == 0 {
		return result, nil
	}
	scope, args := s.runScope(who, q)
	facts, err := s.describeSubjects(ctx, who, scope, args)
	if err != nil || len(facts) == 0 {
		return result, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT r."subject_kind", r."subject_id", r."actor_user_id",
		r."owner_user_id"`+scope, args...)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	seen := make(map[string]bool)
	for rows.Next() {
		var r run
		var owner sql.NullString
		if err := rows.Scan(&r.subject.kind, &r.subject.id, &r.actor, &owner); err != nil {
			return nil, err
		}
		r.owner = owner.String
		fact, count, shown := s.subjectAccess(who, r, facts)
		if count && shown && fact.Group != nil && !seen[fact.Group.ID] {
			seen[fact.Group.ID] = true
			result = append(result, *fact.Group)
		}
	}
	c := collate.New(language.English)
	slices.SortFunc(result, func(a, b Group) int {
		if byName := c.CompareString(a.Name, b.Name); byName != 0 {
			return byName
		}
		return c.CompareString(a.ID, b.ID)
	})
	return result, rows.Err()
}
