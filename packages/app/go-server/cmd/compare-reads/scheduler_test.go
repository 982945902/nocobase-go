package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

type schedulerFixture struct {
	schedules, history readSample
	facts              semanticFacts
}

func newSchedulerFixture(reverse bool) schedulerFixture {
	login := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
	observation := func(at time.Time, body any) readSample {
		return readSample{status: http.StatusOK, body: body, started: at, ended: at.Add(time.Millisecond)}
	}
	var schedules, history []any
	for i, name := range []string{"prune", "flush"} {
		planned := login.Add(time.Duration(i-2) * time.Second)
		duration := 3 * time.Millisecond
		if reverse {
			planned = login.Add(time.Duration(-i-4) * time.Second)
			duration = time.Millisecond
		}
		id := schedulerDigest("main\x00maintenance\x00" + name)
		started := planned.Add(time.Millisecond)
		finished := started.Add(duration)
		lastRun := object{
			"id":     schedulerDigest(id + "\x00" + name + ":" + strconv.FormatInt(planned.UnixMilli(), 10))[:32],
			"status": "succeeded", "triggerType": "scheduled", "scheduledAt": planned.Format(isoMillis),
			"finishedAt": finished.Format(isoMillis), "durationMs": json.Number(strconv.FormatInt(duration.Milliseconds(), 10)),
		}
		run := object{
			"id": lastRun["id"], "scheduleId": id, "scheduleTitle": name, "status": lastRun["status"],
			"triggerType": lastRun["triggerType"], "executionCount": json.Number("1"),
			"scheduledAt": lastRun["scheduledAt"], "startedAt": started.Format(isoMillis),
			"finishedAt": lastRun["finishedAt"], "durationMs": lastRun["durationMs"],
		}
		schedules = append(schedules, object{
			"id": id, "jobName": name, "title": name, "scope": "maintenance", "sourceType": "code",
			"backendName": "memory", "scheduleStatus": "active", "lifecycleState": "active", "enabled": true,
			"running": false, "runCount": json.Number("1"), "succeededCount": json.Number("1"),
			"everyMs": json.Number("3600000"), "timezone": "UTC", "nextRunAt": planned.Add(time.Hour).Format(isoMillis),
			"lastRunAt": run["startedAt"], "lastRun": lastRun,
		})
		history = append(history, run)
	}
	if !reverse {
		history[0], history[1] = history[1], history[0]
	}
	return schedulerFixture{
		schedules: observation(login.Add(2*time.Second), object{"data": schedules, "meta": object{
			"page": json.Number("1"), "pageSize": json.Number("20"), "total": json.Number("2"), "canManage": true,
			"counts": object{"all": json.Number("2"), "active": json.Number("2")},
			"jobs": object{"adapter": "memory", "queues": []any{object{
				"scope": "notifications", "backend": "memory", "counts": object{"waiting": json.Number("0")},
			}}},
		}}),
		history: observation(login.Add(time.Second), object{"data": history, "meta": object{}}),
		facts:   semanticFacts{login: observation(login, nil)},
	}
}

func schedulerRows(sample readSample) []any {
	return asObject(sample.body)["data"].([]any)
}

func schedulerMeta(sample readSample) object {
	return asObject(asObject(sample.body)["meta"])
}

func (f schedulerFixture) compare(other schedulerFixture) (bool, bool) {
	return compareScheduler(readPair{f.schedules, other.schedules}, readPair{f.history, other.history}, f.facts, other.facts)
}

func TestSchedulerSemanticComparison(t *testing.T) {
	left := newSchedulerFixture(false)
	for _, tc := range []struct {
		name   string
		mutate func(*schedulerFixture)
	}{
		{"title changed in both views", func(f *schedulerFixture) {
			asObject(schedulerRows(f.schedules)[0])["title"] = "Other"
			asObject(schedulerRows(f.history)[0])["scheduleTitle"] = "Other"
		}},
		{"title inconsistent across views", func(f *schedulerFixture) {
			asObject(schedulerRows(f.history)[0])["scheduleTitle"] = "Other"
		}},
		{"static schedule order", func(f *schedulerFixture) {
			rows := schedulerRows(f.schedules)
			rows[0], rows[1] = rows[1], rows[0]
		}},
		{"rule change", func(f *schedulerFixture) {
			asObject(schedulerRows(f.schedules)[0])["timezone"] = "America/New_York"
		}},
		{"unexpected next firing", func(f *schedulerFixture) {
			schedule := asObject(schedulerRows(f.schedules)[0])
			next, _ := parseTime(schedule["nextRunAt"])
			schedule["nextRunAt"] = next.Add(time.Second).Format(isoMillis)
		}},
		{"forged occurrence ID in both views", func(f *schedulerFixture) {
			schedule := asObject(schedulerRows(f.schedules)[0])
			asObject(schedule["lastRun"])["id"] = strings.Repeat("a", 32)
			asObject(schedulerRows(f.history)[0])["id"] = strings.Repeat("a", 32)
		}},
		{"last run projection differs from history", func(f *schedulerFixture) {
			schedule := asObject(schedulerRows(f.schedules)[0])
			asObject(schedule["lastRun"])["durationMs"] = json.Number("0")
		}},
		{"coordinated impossible duration", func(f *schedulerFixture) {
			schedule := asObject(schedulerRows(f.schedules)[0])
			asObject(schedule["lastRun"])["durationMs"] = json.Number("120")
			asObject(schedulerRows(f.history)[0])["durationMs"] = json.Number("120")
		}},
		{"launch time outside evidence window", func(f *schedulerFixture) {
			f.facts.login.started = f.facts.login.started.Add(time.Minute)
			f.facts.login.ended = f.facts.login.started
			f.schedules.started = f.facts.login.ended
			f.schedules.ended = f.schedules.started.Add(time.Second)
			f.history.started, f.history.ended = f.schedules.started, f.schedules.ended
		}},
		{"completion after schedule response", func(f *schedulerFixture) {
			f.schedules.started = f.facts.login.started.Add(-10 * time.Second)
			f.schedules.ended = f.schedules.started.Add(time.Millisecond)
			f.facts.login.started, f.facts.login.ended = f.schedules.started, f.schedules.started
		}},
		{"missing login", func(f *schedulerFixture) { f.facts.login = readSample{} }},
		{"history unavailable", func(f *schedulerFixture) { f.history = readSample{} }},
		{"multiple executions", func(f *schedulerFixture) {
			asObject(schedulerRows(f.history)[0])["executionCount"] = json.Number("2")
		}},
		{"result summary changed", func(f *schedulerFixture) {
			asObject(schedulerRows(f.history)[0])["resultSummary"] = object{"deleted": json.Number("1")}
		}},
		{"manual actor attached", func(f *schedulerFixture) {
			asObject(schedulerRows(f.history)[0])["triggeredByUserId"] = "1"
		}},
		{"history reordered against timestamps", func(f *schedulerFixture) {
			rows := schedulerRows(f.history)
			rows[0], rows[1] = rows[1], rows[0]
		}},
		{"queue counts changed", func(f *schedulerFixture) {
			jobs := asObject(schedulerMeta(f.schedules)["jobs"])
			queue := asObject(jobs["queues"].([]any)[0])
			asObject(queue["counts"])["waiting"] = json.Number("1")
		}},
		{"queue definition changed", func(f *schedulerFixture) {
			jobs := asObject(schedulerMeta(f.schedules)["jobs"])
			asObject(jobs["queues"].([]any)[0])["backend"] = "other"
		}},
		{"schedule metadata changed", func(f *schedulerFixture) { schedulerMeta(f.schedules)["canManage"] = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			right := newSchedulerFixture(true)
			tc.mutate(&right)
			if schedules, history := left.compare(right); schedules || history {
				t.Fatalf("unexpected match for schedules=%t, history=%t", schedules, history)
			}
		})
	}
	if schedules, history := left.compare(newSchedulerFixture(true)); !schedules || !history {
		t.Fatalf("validated startup runs did not match: schedules=%t, history=%t", schedules, history)
	}
	if schedules, history := left.compare(newSchedulerFixture(false)); !schedules || !history {
		t.Fatalf("exact responses did not match: schedules=%t, history=%t", schedules, history)
	}
}

func TestSchedulerSemanticComparisonRequiresIntervalFirstRun(t *testing.T) {
	for _, field := range []struct {
		name  string
		value any
	}{
		{"cron", "0 * * * *"},
		{"runCount", json.Number("2")},
		{"sourceType", "managed"},
	} {
		t.Run(field.name, func(t *testing.T) {
			left, right := newSchedulerFixture(false), newSchedulerFixture(true)
			for _, sample := range []readSample{left.schedules, right.schedules} {
				asObject(schedulerRows(sample)[0])[field.name] = field.value
			}
			if schedules, history := left.compare(right); schedules || history {
				t.Fatalf("matched without evidence of an interval first run: schedules=%t, history=%t", schedules, history)
			}
		})
	}
}

func TestSchedulerHistoryPagination(t *testing.T) {
	fill := func(f schedulerFixture) schedulerFixture {
		rows := make([]any, 0, schedulerPageSize)
		for i := range schedulerPageSize - 2 {
			planned := f.facts.login.started.Add(time.Duration(-i) * time.Millisecond).Format(isoMillis)
			rows = append(rows, object{"id": strconv.Itoa(i), "scheduleId": "historical", "scheduleTitle": "Historical", "scheduledAt": planned})
		}
		rows = append(rows, schedulerRows(f.history)...)
		asObject(f.history.body)["data"] = rows
		schedulerMeta(f.history)["nextPageToken"] = schedulerCursor(asObject(rows[len(rows)-1]))
		return f
	}
	left := fill(newSchedulerFixture(false))
	right := fill(newSchedulerFixture(true))
	if schedules, history := left.compare(right); !schedules || history {
		t.Fatalf("changed pagination boundary: schedules=%t, history=%t", schedules, history)
	}
	// Share the 'flush' run so 'prune' is last in both histories.
	leftRows, rightRows := schedulerRows(left.history), schedulerRows(right.history)
	rightRows[schedulerPageSize-1] = rightRows[schedulerPageSize-2]
	rightRows[schedulerPageSize-2] = leftRows[schedulerPageSize-2]
	schedulerRows(right.schedules)[1] = schedulerRows(left.schedules)[1]
	schedulerMeta(right.history)["nextPageToken"] = schedulerCursor(asObject(rightRows[schedulerPageSize-1]))
	if schedules, history := left.compare(right); !schedules || !history {
		t.Fatalf("validated pagination boundary: schedules=%t, history=%t", schedules, history)
	}
	stable := asObject(rightRows[0])
	stable["reason"] = "changed"
	if schedules, history := left.compare(right); !schedules || history {
		t.Fatalf("changed unrelated history: schedules=%t, history=%t", schedules, history)
	}
	delete(stable, "reason")
	schedulerMeta(right.history)["unknown"] = true
	if schedules, history := left.compare(right); !schedules || history {
		t.Fatalf("changed history metadata: schedules=%t, history=%t", schedules, history)
	}
	delete(schedulerMeta(right.history), "unknown")
	schedulerMeta(right.history)["nextPageToken"] = "forged"
	if schedules, history := left.compare(right); schedules || history {
		t.Fatalf("forged pagination cursor: schedules=%t, history=%t", schedules, history)
	}
}

func TestSchedulerSemanticReportExplainsStrictDifferences(t *testing.T) {
	left, right := newSchedulerFixture(false), newSchedulerFixture(true)
	pair := map[string]readPair{
		schedulesPath: {left.schedules, right.schedules}, occurrencesPath: {left.history, right.history},
	}
	var out bytes.Buffer
	reportSemantic(&out, pair, left.facts, right.facts, "", time.Hour, 3)
	if want := "semantic_matched=2 semantic_checked=2 semantic_explained_differences=2 semantic_unexplained_differences=1"; !strings.Contains(out.String(), want) {
		t.Errorf("semantic report lacks %q:\n%s", want, &out)
	}
}
