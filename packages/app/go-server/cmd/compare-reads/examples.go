package main

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	jobsRulesPath        = "/api/jobsExample/rules"
	serviceStatusPath    = "/api/serviceProviderExample/status"
	realtimeCounterPath  = "/api/realtimeExample/counter"
	realtimePersonalPath = "/api/realtimeExample/personal"
	realtimeStatePath    = "/api/realtimeExample/state"
	realtimeRoomPath     = "/api/realtimeExample/rooms/"
	unknownRoomID        = "00000000-0000-4000-8000-000000000000"
	jobsScope            = "@nocobase/app-plugin-jobs-example"
	heartbeatName        = "heartbeat"
	heartbeatInterval    = time.Minute
)

var (
	jobsRevisionPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
	roomIDPattern       = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
)

func readJobsRuleRevision(path string) string {
	if path == "" {
		return ""
	}
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, 35))
	revision := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	if err != nil || !jobsRevisionPattern.MatchString(revision) {
		return ""
	}
	return revision
}

func startupTime(t time.Time, login readSample) bool {
	return !t.Before(login.started.Add(-startupWindow)) && !t.After(login.ended.Add(clockTolerance))
}

func compareServiceStatus(pair readPair, reference, candidate semanticFacts) bool {
	for _, observation := range [...]struct{ sample, login readSample }{
		{pair.reference, reference.login}, {pair.candidate, candidate.login},
	} {
		data := asObject(asObject(observation.sample.body)["data"])
		started, ok := parseTime(data["startedAt"])
		if !ok || !validSchedulerObservation(observation.login, observation.sample) || !startupTime(started, observation.login) ||
			data["service"] != "@nocobase/app-plugin-service-provider-example" || data["status"] != "ready" {
			return false
		}
	}
	return pair.ok() && sameExampleData(pair, "startedAt")
}

// Replace only a field whose presence and value on both sides were checked.
func sameExampleData(pair readPair, key string) bool {
	left, right := asObject(pair.reference.body), maps.Clone(asObject(pair.candidate.body))
	data := maps.Clone(asObject(right["data"]))
	data[key] = asObject(left["data"])[key]
	right["data"] = data
	return reflect.DeepEqual(left, right)
}

func compareRealtimeSnapshots(counter, personal readPair, reference, candidate semanticFacts) (bool, bool) {
	if !counter.ok() || !personal.ok() ||
		!freshRealtimeSnapshots(counter.reference, personal.reference, reference.login) ||
		!freshRealtimeSnapshots(counter.candidate, personal.candidate, candidate.login) {
		return false, false
	}
	return sameExampleData(counter, "updatedAt"), sameExampleData(personal, "updatedAt")
}

func freshRealtimeSnapshots(counter, personal, login readSample) bool {
	if !validSchedulerObservation(login, counter) || personal.started.Before(counter.ended) || personal.ended.Before(personal.started) {
		return false
	}
	first := asObject(asObject(counter.body)["data"])
	second := asObject(asObject(personal.body)["data"])
	created, ok := parseTime(first["updatedAt"])
	// The alphabetically first counter read creates a shared zero snapshot.
	return ok && first["value"] == json.Number("0") && second["value"] == json.Number("0") &&
		second["updatedAt"] == first["updatedAt"] && inWindow(created, counter.started, counter.ended)
}

type realtimeRoomEvidence struct {
	id           string
	own, unknown readSample
}

func roomState(sample readSample) (object, string) {
	room := asObject(asObject(asObject(sample.body)["data"])["room"])
	id, _ := room["id"].(string)
	return room, id
}

func (d deployment) observeRealtimeRoom(state readSample, username string) realtimeRoomEvidence {
	id := ownedRoomID(state, d.login, username)
	if id == "" {
		return realtimeRoomEvidence{}
	}
	probe := func(id string) readSample {
		started := time.Now()
		// A failed companion read only invalidates the evidence. Its URL can
		// contain a private room ID, so the transport error must stay local.
		status, body, err := d.request(realtimeRoomPath+id, nil)
		if err != nil {
			return readSample{}
		}
		return readSample{status: status, body: body, started: started, ended: time.Now()}
	}
	return realtimeRoomEvidence{id: id, own: probe(id), unknown: probe(unknownRoomID)}
}

func ownedRoomID(state, login readSample, username string) string {
	if state.status != http.StatusOK || !validSchedulerObservation(login, state) {
		return ""
	}
	user := asObject(asObject(login.body)["user"])
	id, ok := user["id"].(string)
	data := asObject(asObject(state.body)["data"])
	room, roomID := roomState(state)
	if !ok || id == "" || user["username"] != username || data["userId"] != id || room["allowed"] != false ||
		!roomIDPattern.MatchString(roomID) || roomID == unknownRoomID {
		return ""
	}
	return roomID
}

func validateRoom(state readSample, facts semanticFacts, username string) bool {
	id := ownedRoomID(state, facts.login, username)
	evidence := facts.realtimeRoom
	if id == "" || evidence.id != id {
		return false
	}
	// The owner encounters the deny policy for an existing room. An unknown
	// ID reaches the same handler but fails the ownership lookup first.
	own, unknown := evidence.own, evidence.unknown
	return !own.started.Before(state.ended) && !own.ended.Before(own.started) && !unknown.started.Before(own.ended) &&
		!unknown.ended.Before(unknown.started) && unknown.ended.Sub(state.ended) < time.Hour &&
		roomError(own, http.StatusForbidden, "PERMISSION_DENIED", "ROOM_FORBIDDEN") &&
		roomError(unknown, http.StatusNotFound, "NOT_FOUND", "ROOM_NOT_FOUND")
}

func roomError(sample readSample, code int, status, reason string) bool {
	body := asObject(asObject(sample.body)["error"])
	return sample.status == code && body["code"] == json.Number(strconv.Itoa(code)) &&
		body["status"] == status && body["domain"] == "realtimeExample" && body["reason"] == reason
}

func compareRealtimeState(pair readPair, reference, candidate semanticFacts, username string) bool {
	if !pair.ok() || !validateRoom(pair.reference, reference, username) || !validateRoom(pair.candidate, candidate, username) {
		return false
	}
	left, leftID := roomState(pair.reference)
	right, _ := roomState(pair.candidate)
	room := maps.Clone(right)
	room["id"] = leftID
	if !reflect.DeepEqual(left, room) {
		return false
	}
	// The rest of the state, including userId, still has to match exactly.
	return sameExampleData(pair, "room")
}

type jobsRules struct {
	root object
	rows []any
	run  object
}

func readJobsRules(sample, login readSample) (jobsRules, bool) {
	root := asObject(sample.body)
	rows, ok := root["data"].([]any)
	if !ok || len(rows) != 4 || asObject(root["meta"])["total"] != json.Number("4") || !validSchedulerObservation(login, sample) {
		return jobsRules{}, false
	}
	for i, name := range [...]string{heartbeatName, "interval", "limited", "cron"} {
		if asObject(rows[i])["name"] != name {
			return jobsRules{}, false
		}
	}
	heartbeat := asObject(rows[0])
	next, nextOK := parseTime(heartbeat["nextRunAt"])
	runs, runsOK := heartbeat["runs"].([]any)
	if heartbeat["builtIn"] != true || heartbeat["state"] != "active" ||
		!reflect.DeepEqual(heartbeat["options"], object{"every": json.Number("60000")}) ||
		!nextOK || !next.After(sample.started) || !runsOK || len(runs) > 1 ||
		heartbeat["firings"] != json.Number(strconv.Itoa(len(runs))) {
		return jobsRules{}, false
	}
	if len(runs) == 0 {
		// An unclaimed first firing is due immediately, at registration.
		return jobsRules{root: root, rows: rows}, startupTime(next, login) && inWindow(next, sample.started, sample.ended)
	}
	run := asObject(runs[0])
	planned, plannedOK := parseTime(run["scheduledAt"])
	started, startedOK := parseTime(run["runAt"])
	_, hasReason := run["reason"]
	if !plannedOK || !startedOK || !startupTime(planned, login) || run["outcome"] != "succeeded" || hasReason ||
		started.Before(planned) || started.After(sample.ended.Add(clockTolerance)) || started.Sub(planned) > startupWindow ||
		next.UnixMilli()-planned.UnixMilli() != heartbeatInterval.Milliseconds() {
		return jobsRules{}, false
	}
	return jobsRules{root: root, rows: rows, run: run}, true
}

func compareJobsRules(pair readPair, reference, candidate semanticFacts) bool {
	left, leftOK := readJobsRules(pair.reference, reference.login)
	right, rightOK := readJobsRules(pair.candidate, candidate.login)
	if !pair.ok() || !leftOK || !rightOK || (left.run == nil) != (right.run == nil) {
		return false
	}
	leftHeartbeat := asObject(left.rows[0])
	heartbeat := maps.Clone(asObject(right.rows[0]))
	heartbeat["nextRunAt"] = leftHeartbeat["nextRunAt"]
	if left.run != nil {
		if !validHeartbeatIDs(left.run, right.run, candidate.jobsRuleRevision) {
			return false
		}
		run := maps.Clone(right.run)
		for _, key := range [...]string{"jobId", "scheduledAt", "runAt"} {
			run[key] = left.run[key]
		}
		heartbeat["runs"] = []any{run}
	}
	rows := append([]any{heartbeat}, right.rows[1:]...)
	body := maps.Clone(right.root)
	body["data"] = rows
	return reflect.DeepEqual(left.root, body)
}

func validHeartbeatIDs(reference, candidate object, revision string) bool {
	if !jobsRevisionPattern.MatchString(revision) {
		return false
	}
	// readJobsRules established canonical timestamps for both occurrences.
	left, _ := parseTime(reference["scheduledAt"])
	right, _ := parseTime(candidate["scheduledAt"])
	// The original in-memory executor embeds the planned epoch millisecond.
	// The native SDK rule adds its storage revision to the occurrence seed.
	scheduleID := schedulerDigest(appBasePath[1:] + "\x00" + jobsScope + "\x00" + heartbeatName)
	identity := scheduleID + "\x00" + heartbeatName + "\x00" + revision + ":" + strconv.FormatInt(right.UnixMilli(), 10)
	return reference["jobId"] == heartbeatName+":"+strconv.FormatInt(left.UnixMilli(), 10) &&
		candidate["jobId"] == schedulerDigest(identity)[:32]
}
