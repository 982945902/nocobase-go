package scheduler

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/jobs"
)

func TestPostgresSDKRuleLifecycle(t *testing.T) {
	db := postgresFixture(t)
	ctx := t.Context()
	setup := func() *Service {
		t.Helper()
		s, err := New(db, config.Config{})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := setup()
	limit := 1
	job := Job{
		Scope: "example.rules", Name: "limited", Internal: true, Every: time.Hour, Limit: &limit, Timezone: "America/New_York",
		Payload: map[string]any{"rule": "custom"},
		Execute: func(context.Context, Run) (map[string]any, error) { return nil, nil },
	}
	put := func(s *Service, value Job, registerOnly bool) {
		t.Helper()
		if err := s.PutRule(ctx, value, registerOnly); err != nil {
			t.Fatal(err)
		}
	}
	list := func(s *Service, scope string) []Rule {
		t.Helper()
		rules, err := s.ListRules(ctx, scope)
		if err != nil {
			t.Fatal(err)
		}
		return rules
	}
	claim := func(s *Service) firing {
		t.Helper()
		item, _, err := s.findWork(ctx)
		if err != nil || item.definitionID == "" {
			t.Fatalf("expected due rule, got %+v, %v", item, err)
		}
		run, err := s.claim(ctx, item)
		if err != nil || run.ID == "" {
			t.Fatalf("expected a claim, got %+v, %v", run, err)
		}
		return run
	}

	put(s, job, true)
	if rules := list(s, job.Scope); len(rules) != 0 {
		t.Fatalf("register-only wrote rules: %+v", rules)
	}
	if err := s.RegisterJob(ctx, job); err == nil {
		t.Fatal("regular registration replaced an SDK handler registered without a rule")
	}
	put(s, job, false)
	before := list(s, job.Scope)
	if len(before) != 1 || before[0].NextRunAt.IsZero() {
		t.Fatalf("new rule not scheduled: %+v", before)
	}
	put(s, job, false)
	if got := list(s, job.Scope); len(got) != 1 || !got[0].NextRunAt.Equal(before[0].NextRunAt) {
		t.Fatalf("same rule changed planned firing: %+v", got)
	}
	if got := list(s, "other.rules"); len(got) != 0 {
		t.Fatalf("another scope can list the rule: %+v", got)
	}
	if _, err := s.visibleDefinition(ctx, db, s.jobID(job.Scope, job.Name)); err == nil {
		t.Fatal("administration can resolve SDK rule")
	}

	restarted := setup()
	defaultJob := job
	defaultJob.Every, defaultJob.Payload, defaultJob.Limit, defaultJob.Timezone = 2*time.Hour, nil, nil, ""
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := restarted.PutRule(canceled, defaultJob, true); err != nil {
		t.Fatalf("register-only accessed PostgreSQL: %v", err)
	}
	if got := list(restarted, job.Scope); len(got) != 1 || got[0].Every != job.Every || got[0].Timezone != job.Timezone {
		t.Fatalf("register-only changed persisted options: %+v", got)
	}
	first := claim(restarted)
	if first.Payload["rule"] != "custom" || !first.ScheduledAt.Equal(before[0].NextRunAt) || first.RunAt.Before(first.ScheduledAt) || !first.NextRunAt.IsZero() {
		t.Fatalf("restart claimed incorrect persisted rule: %+v", first.Run)
	}
	put(restarted, job, false)
	if got := list(restarted, job.Scope); len(got) != 1 || !got[0].NextRunAt.IsZero() || got[0].Limit == nil || *got[0].Limit != limit {
		t.Fatalf("same rule restarted exhausted limit: %+v", got)
	}

	// A replacement on another instance can use the callback registered before
	// that replacement. The old claim keeps its lease and can finish normally.
	job.Every = 3 * time.Hour
	put(s, job, false)
	assertRuleFinished(t, restarted, first)
	second := claim(restarted)
	if second.ID == first.ID || !second.NextRunAt.IsZero() {
		t.Fatalf("replacement failed to restart limit or reused claim: %+v", second.Run)
	}
	if err := s.RemoveRule(ctx, job.Scope, job.Name); err != nil {
		t.Fatal(err)
	}
	if got := list(s, job.Scope); len(got) != 0 {
		t.Fatalf("removed rule still listed: %+v", got)
	}
	put(s, job, false)
	assertRuleFinished(t, restarted, second)
	third := claim(restarted)
	if third.ID == second.ID {
		t.Fatal("recreated rule reused old occurrence identity")
	}
	assertRuleFinished(t, restarted, third)

	future := job
	future.PersistOnly = true
	future.From = time.Now().Add(time.Hour)
	for _, name := range []string{"second", "first"} {
		future.Name = name
		put(s, future, false)
	}
	if got := list(s, job.Scope); len(got) != 3 || got[0].Name != "first" || got[1].Name != "second" || got[2].Name != job.Name {
		t.Fatalf("rule list was not sorted by firing time then name with ended rules last: %+v", got)
	}
}

func TestPostgresSDKRuleAdminIsolationAndDetach(t *testing.T) {
	db := postgresFixture(t)
	ctx := t.Context()
	s, err := New(db, config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	job := Job{Scope: "example.rules", Name: "admin", Every: time.Hour,
		Execute: func(context.Context, Run) (map[string]any, error) { return nil, nil }}
	if err := s.RegisterJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := s.PutRule(ctx, job, false); err == nil {
		t.Fatal("accepted a rule without Internal")
	}
	job.Internal = true
	for _, registerOnly := range []bool{false, true} {
		if err := s.PutRule(ctx, job, registerOnly); err == nil {
			t.Fatal("accepted an existing administration schedule as a rule")
		}
	}
	if err := s.RemoveRule(ctx, job.Scope, job.Name); err == nil {
		t.Fatal("accepted removal of an existing administration schedule")
	}
	job.Name, job.Every, job.Cron, job.Immediately, job.PersistOnly = "orphan", 0, "0 0 * * *", true, true
	if err := s.PutRule(ctx, job, false); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterJob(ctx, job); err == nil {
		t.Fatal("regular registration accepted a conflicting SDK rule")
	}
	// Remove the due admin firing from contention to observe SDK bindings.
	if err := s.setNext(ctx, db, s.jobID(job.Scope, "admin"), time.Time{}); err != nil {
		t.Fatal(err)
	}
	if item, _, err := s.findWork(ctx); err != nil || item.definitionID != "" {
		t.Fatalf("persist-only bound a local handler: %+v, %v", item, err)
	}
	rules, err := s.ListRules(ctx, job.Scope)
	if err != nil || len(rules) != 1 || rules[0].Name != job.Name || rules[0].Cron != job.Cron || rules[0].Timezone != "" || rules[0].NextRunAt.IsZero() || rules[0].NextRunAt.After(time.Now()) {
		t.Fatalf("orphan rule missing or not scheduled immediately: %+v, %v", rules, err)
	}
	job.PersistOnly = false
	if err := s.PutRule(ctx, job, true); err != nil {
		t.Fatal(err)
	}
	item, _, err := s.findWork(ctx)
	if err != nil || item.definitionID == "" {
		t.Fatalf("register-only did not attach: %+v, %v", item, err)
	}
	if err := s.DetachRule(job.Scope, job.Name); err != nil {
		t.Fatal(err)
	}
	if run, err := s.claim(ctx, item); err != nil || run.ID != "" {
		t.Fatalf("detached rule could still be claimed: %+v, %v", run, err)
	}
	if err := s.PutRule(ctx, job, true); err != nil {
		t.Fatal(err)
	}
	run, err := s.claim(ctx, item)
	if err != nil || run.ID == "" || !run.NextRunAt.After(run.RunAt) {
		t.Fatalf("cron rule with omitted timezone did not plan its next tick: %+v, %v", run, err)
	}
	assertRuleFinished(t, s, run)
	if err := s.RemoveRule(ctx, job.Scope, rules[0].Name); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ListRules(ctx, job.Scope); err != nil || len(got) != 0 {
		t.Fatalf("orphan cleanup left SDK rules: %+v, %v", got, err)
	}
}

func TestPostgresSDKRuleWorkerFinishesRemovedClaim(t *testing.T) {
	db := postgresFixture(t)
	ctx := t.Context()
	s, err := New(db, config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan Run, 1)
	released := make(chan struct{})
	limit := 1
	job := Job{Scope: "example.rules", Name: "worker", Internal: true, Every: time.Hour, Limit: &limit,
		Execute: func(ctx context.Context, run Run) (map[string]any, error) {
			started <- run
			select {
			case <-released:
				return nil, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}}
	if err := s.PutRule(ctx, job, false); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	var run Run
	select {
	case run = <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("scheduler worker did not start the SDK callback")
	}
	if err := s.RemoveRule(ctx, job.Scope, job.Name); err != nil {
		t.Fatal(err)
	}
	if err := s.DetachRule(job.Scope, job.Name); err != nil {
		t.Fatal(err)
	}
	close(released)
	waitStatus(t, db, run.ID, "succeeded")

	job.Execute = func(_ context.Context, run Run) (map[string]any, error) {
		started <- run
		return nil, jobs.ErrInterrupted
	}
	if err := s.PutRule(ctx, job, false); err != nil {
		t.Fatal(err)
	}
	select {
	case run = <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("scheduler worker did not start the recreated SDK rule")
	}
	waitStatus(t, db, run.ID, "interrupted")
}

func assertRuleFinished(t *testing.T, s *Service, run firing) {
	t.Helper()
	ctx := t.Context()
	if err := s.finish(ctx, run, "succeeded", "", nil, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	var status sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT "status" FROM "schedule_occurrences" WHERE "id"=?`, run.ID).Scan(&status); err != nil || status.String != "succeeded" {
		t.Fatalf("claimed run did not finish: %q, %v", status.String, err)
	}
}
