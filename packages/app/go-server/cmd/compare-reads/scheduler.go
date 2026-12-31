package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"reflect"
	"strconv"
	"time"
)

const (
	schedulesPath     = "/api/scheduler/schedules"
	occurrencesPath   = "/api/scheduler/occurrences"
	schedulerPageSize = 20

	// An independently started fixture has no shared interval phase. The login
	// is the first observed request and bounds how far back we trust a first run.
	startupWindow = 30 * time.Second
)

type schedulerPage struct {
	root, meta object
	rows       []any
	byID       map[string]object
}

func readSchedulerPage(sample readSample) (schedulerPage, bool) {
	root := asObject(sample.body)
	meta := asObject(root["meta"])
	rows, ok := root["data"].([]any)
	if !ok || meta == nil || len(rows) > schedulerPageSize {
		return schedulerPage{}, false
	}
	byID := make(map[string]object, len(rows))
	for _, value := range rows {
		row := asObject(value)
		id, ok := row["id"].(string)
		if !ok || id == "" || byID[id] != nil {
			return schedulerPage{}, false
		}
		byID[id] = row
	}
	return schedulerPage{root, meta, rows, byID}, true
}

func schedulerInt(value any) int64 {
	number, ok := value.(json.Number)
	if !ok {
		return -1
	}
	n, err := number.Int64()
	if err != nil || n < 0 {
		return -1
	}
	return n
}

func (p schedulerPage) validSchedules() bool {
	total := schedulerInt(p.meta["total"])
	counts := asObject(p.meta["counts"])
	_, canManage := p.meta["canManage"].(bool)
	jobs := asObject(p.meta["jobs"])
	queues, hasQueues := jobs["queues"].([]any)
	if total < 0 || int64(len(p.rows)) != min(total, schedulerPageSize) ||
		schedulerInt(p.meta["page"]) != 1 || schedulerInt(p.meta["pageSize"]) != schedulerPageSize ||
		schedulerInt(counts["all"]) != total || !canManage || !hasQueues {
		return false
	}
	for _, value := range queues {
		queue := asObject(value)
		scope, scopeOK := queue["scope"].(string)
		backend, backendOK := queue["backend"].(string)
		if !scopeOK || scope == "" || !backendOK || backend == "" {
			return false
		}
	}
	for _, row := range p.byID {
		if title, ok := row["title"].(string); !ok || title == "" {
			return false
		}
		if next, present := row["nextRunAt"]; present {
			if _, ok := parseTime(next); !ok || row["scheduleStatus"] != "active" {
				return false
			}
		}
	}
	return true
}

func (p schedulerPage) validOccurrences(schedules schedulerPage) bool {
	var previousTime time.Time
	var previousID string
	for _, value := range p.rows {
		row := asObject(value)
		id := row["id"].(string)
		scheduleID, idOK := row["scheduleId"].(string)
		title, titleOK := row["scheduleTitle"].(string)
		planned, timeOK := parseTime(row["scheduledAt"])
		if !idOK || scheduleID == "" || !titleOK || title == "" || !timeOK ||
			(!previousTime.IsZero() && (planned.After(previousTime) || (planned.Equal(previousTime) && id >= previousID))) {
			return false
		}
		if schedule := schedules.byID[scheduleID]; schedule != nil && title != schedule["title"] {
			return false
		}
		previousTime, previousID = planned, id
	}
	if token, present := p.meta["nextPageToken"]; present {
		return len(p.rows) == schedulerPageSize && token == schedulerCursor(asObject(p.rows[len(p.rows)-1]))
	}
	return true
}

func schedulerCursor(row object) string {
	encoded, _ := json.Marshal([]any{"runs", row["scheduledAt"], row["id"]})
	return base64.RawURLEncoding.EncodeToString(encoded)
}

// Both memory implementations derive the occurrence ID from the definition,
// job name and planned millisecond. Recompute it before matching startup runs.
func schedulerDigest(identity string) string {
	digest := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(digest[:])
}

func startupOccurrence(schedule, occurrence object, login, list, history readSample) bool {
	if occurrence == nil || !validSchedulerObservation(login, list) || !validSchedulerObservation(login, history) ||
		schedule["sourceType"] != "code" || schedule["scheduleStatus"] != "active" ||
		schedule["enabled"] != true || schedule["lifecycleState"] != "active" || schedule["running"] != false ||
		schedulerInt(schedule["runCount"]) != 1 || schedulerInt(schedule["succeededCount"]) != 1 ||
		occurrence["scheduleId"] != schedule["id"] || occurrence["scheduleTitle"] != schedule["title"] ||
		occurrence["triggerType"] != "scheduled" || occurrence["status"] != "succeeded" ||
		schedulerInt(occurrence["executionCount"]) != 1 {
		return false
	}
	if _, exists := occurrence["triggeredByUserId"]; exists {
		return false
	}
	every := schedulerInt(schedule["everyMs"])
	if _, cron := schedule["cron"]; cron || every <= int64(startupWindow/time.Millisecond) {
		return false
	}
	id := schedule["id"].(string)
	scope, scopeOK := schedule["scope"].(string)
	jobName, nameOK := schedule["jobName"].(string)
	if !scopeOK || scope == "" || !nameOK || jobName == "" ||
		id != schedulerDigest(appBasePath[1:]+"\x00"+scope+"\x00"+jobName) {
		return false
	}
	planned, plannedOK := parseTime(occurrence["scheduledAt"])
	started, startedOK := parseTime(occurrence["startedAt"])
	finished, finishedOK := parseTime(occurrence["finishedAt"])
	next, nextOK := parseTime(schedule["nextRunAt"])
	duration := schedulerInt(occurrence["durationMs"])
	if !plannedOK || !startedOK || !finishedOK || !nextOK || duration < 0 ||
		schedule["lastRunAt"] != occurrence["startedAt"] ||
		planned.Before(login.started.Add(-startupWindow)) || planned.After(login.ended.Add(clockTolerance)) ||
		started.Before(planned) || finished.Before(started) ||
		finished.After(list.ended.Add(clockTolerance)) || finished.After(history.ended.Add(clockTolerance)) ||
		finished.Sub(planned) > startupWindow || duration > finished.Sub(started).Milliseconds()+1 ||
		next.UnixMilli()-planned.UnixMilli() != every || !next.After(list.started) || !next.After(history.started) {
		return false
	}
	return occurrence["id"] == schedulerDigest(id + "\x00" + jobName + ":" + strconv.FormatInt(planned.UnixMilli(), 10))[:32]
}

func validSchedulerObservation(login, response readSample) bool {
	return login.status == http.StatusOK && !login.started.IsZero() && !login.ended.Before(login.started) &&
		!response.started.Before(login.ended) && !response.ended.Before(response.started)
}

var schedulerLastRunFields = [...]string{"id", "status", "triggerType", "reason", "scheduledAt", "finishedAt", "durationMs"}

func schedulerLastOccurrence(schedule object, history schedulerPage) object {
	lastRun := asObject(schedule["lastRun"])
	id, _ := lastRun["id"].(string)
	occurrence := history.byID[id]
	if occurrence == nil {
		return nil
	}
	projection := make(object, len(schedulerLastRunFields))
	for _, key := range schedulerLastRunFields {
		if value, present := occurrence[key]; present {
			projection[key] = value
		}
	}
	if schedule["id"] != occurrence["scheduleId"] || !reflect.DeepEqual(lastRun, projection) {
		return nil
	}
	return occurrence
}

// Compare static schedule definitions and metadata in wire order. History is
// matched by exact occurrence ID or by the independently validated first run
// of the same interval definition, after checking each history's own order.
func compareScheduler(schedules, occurrences readPair, reference, candidate semanticFacts) (bool, bool) {
	left, leftOK := readSchedulerPage(schedules.reference)
	right, rightOK := readSchedulerPage(schedules.candidate)
	if !schedules.ok() || !leftOK || !rightOK || !left.validSchedules() || !right.validSchedules() {
		return false, false
	}
	leftHistory, leftOK := readSchedulerPage(occurrences.reference)
	rightHistory, rightOK := readSchedulerPage(occurrences.candidate)
	validHistory := occurrences.ok() && leftOK && rightOK && leftHistory.validOccurrences(left) && rightHistory.validOccurrences(right)

	matchedSchedules := len(left.rows) == len(right.rows)
	scheduleRows := make([]any, len(right.rows))
	startupMatches := make(map[string]string)
	if matchedSchedules {
		for index, value := range right.rows {
			a, b := asObject(left.rows[index]), asObject(value)
			scheduleRows[index] = b
			if reflect.DeepEqual(a, b) {
				continue
			}
			if !validHistory || a["id"] != b["id"] {
				matchedSchedules = false
				break
			}
			ar, br := schedulerLastOccurrence(a, leftHistory), schedulerLastOccurrence(b, rightHistory)
			if !startupOccurrence(a, ar, reference.login, schedules.reference, occurrences.reference) ||
				!startupOccurrence(b, br, candidate.login, schedules.candidate, occurrences.candidate) {
				matchedSchedules = false
				break
			}
			normalized := maps.Clone(b)
			for _, key := range [...]string{"nextRunAt", "lastRunAt", "lastRun"} {
				normalized[key] = a[key]
			}
			if !reflect.DeepEqual(a, normalized) || !sameStartupOccurrence(ar, br) {
				matchedSchedules = false
				break
			}
			scheduleRows[index] = normalized
			startupMatches[br["id"].(string)] = ar["id"].(string)
		}
	}
	if matchedSchedules {
		body := maps.Clone(right.root)
		body["data"] = scheduleRows
		matchedSchedules = reflect.DeepEqual(left.root, body)
	}
	if !validHistory {
		return matchedSchedules, false
	}
	if reflect.DeepEqual(leftHistory.root, rightHistory.root) {
		return matchedSchedules, true
	}
	if !matchedSchedules || len(leftHistory.rows) != len(rightHistory.rows) {
		return matchedSchedules, false
	}
	return matchedSchedules, compareSchedulerHistory(leftHistory, rightHistory, startupMatches)
}

func sameStartupOccurrence(a, b object) bool {
	normalized := maps.Clone(b)
	for _, key := range [...]string{"id", "scheduledAt", "startedAt", "finishedAt", "durationMs"} {
		normalized[key] = a[key]
	}
	return reflect.DeepEqual(a, normalized)
}

func compareSchedulerHistory(left, right schedulerPage, startupMatches map[string]string) bool {
	matched := make(map[string]bool, len(right.rows))
	for _, value := range right.rows {
		row := asObject(value)
		id := row["id"].(string)
		leftID, startup := startupMatches[id]
		if !startup {
			leftID = id
		}
		if matched[leftID] || (!startup && !reflect.DeepEqual(left.byID[leftID], row)) {
			return false
		}
		matched[leftID] = true
	}
	body := maps.Clone(right.root)
	body["data"] = left.rows
	if _, hasCursor := right.meta["nextPageToken"]; hasCursor {
		leftLast := asObject(left.rows[len(left.rows)-1])
		rightLast := asObject(right.rows[len(right.rows)-1])
		if startupMatches[rightLast["id"].(string)] == leftLast["id"] {
			meta := maps.Clone(right.meta)
			meta["nextPageToken"] = schedulerCursor(leftLast)
			body["meta"] = meta
		}
	}
	return reflect.DeepEqual(left.root, body)
}
