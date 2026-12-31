package main

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"time"
)

const (
	installPath     = "/api/agents/dist/installScript"
	getSessionPath  = "/api/auth/get-session"
	listSessionPath = "/api/auth/list-sessions"
	connectionsPath = "/api/databaseExplorer/connections"
	indexingPath    = "/api/knowledge/indexingSettings/status"
	mailPath        = "/api/mail/settings/overview"

	// Allow for millisecond serialization and small local clock adjustments.
	clockTolerance = 2 * time.Second
	isoMillis      = "2006-01-02T15:04:05.000Z"
)

var semanticPaths = [...]string{
	installPath, getSessionPath, listSessionPath, connectionsPath, indexingPath, mailPath, schedulesPath, occurrencesPath,
	jobsRulesPath, serviceStatusPath, realtimeCounterPath, realtimePersonalPath, realtimeStatePath,
}

type readSample struct {
	status         int
	body           any
	started, ended time.Time
}

type readPair struct{ reference, candidate readSample }

type semanticFacts struct {
	appURL           string
	database         string
	login            readSample
	jobsRuleRevision string
	realtimeRoom     realtimeRoomEvidence
}

func (d deployment) read(path string, login []byte, observe bool) readSample {
	var sample readSample
	if observe {
		sample.started = time.Now()
	}
	sample.status, sample.body = d.fetch(path, login)
	if observe {
		sample.ended = time.Now()
	}
	return sample
}

func (p readPair) ok() bool {
	return p.reference.status == http.StatusOK && p.candidate.status == http.StatusOK
}

func reportSemantic(w io.Writer, observations map[string]readPair, reference, candidate semanticFacts, username string, ttl time.Duration, strictMismatches int) {
	get, list := observations[getSessionPath], observations[listSessionPath]
	getMatch, listMatch := compareSessions(get, list, reference, candidate, username, ttl)
	schedulesMatch, occurrencesMatch := compareScheduler(observations[schedulesPath], observations[occurrencesPath], reference, candidate)
	counterMatch, personalMatch := compareRealtimeSnapshots(observations[realtimeCounterPath], observations[realtimePersonalPath], reference, candidate)
	matched, explained := 0, 0
	for _, path := range semanticPaths {
		pair, present := observations[path]
		if !present {
			fmt.Fprintf(w, "semantic unavailable %s (not in comparison)\n", path)
			continue
		}
		if !pair.ok() {
			fmt.Fprintf(w, "semantic rejected %s (expected two HTTP 200 responses)\n", path)
			continue
		}
		var valid bool
		switch path {
		case installPath:
			valid = compareInstallScript(pair, reference.appURL, candidate.appURL)
		case getSessionPath:
			valid = getMatch
		case listSessionPath:
			valid = listMatch
		case connectionsPath:
			valid = compareConnections(pair, reference.database, candidate.database)
		case indexingPath:
			valid = compareIndexingStatus(pair)
		case mailPath:
			valid = compareMailOverview(pair, reference.appURL, candidate.appURL)
		case schedulesPath:
			valid = schedulesMatch
		case occurrencesPath:
			valid = occurrencesMatch
		case jobsRulesPath:
			valid = compareJobsRules(pair, reference, candidate)
		case serviceStatusPath:
			valid = compareServiceStatus(pair, reference, candidate)
		case realtimeCounterPath:
			valid = counterMatch
		case realtimePersonalPath:
			valid = personalMatch
		case realtimeStatePath:
			valid = compareRealtimeState(pair, reference, candidate, username)
		}
		if valid {
			matched++
			if !reflect.DeepEqual(pair.reference.body, pair.candidate.body) {
				explained++
			}
			fmt.Fprintf(w, "semantic matched %s\n", path)
		} else {
			fmt.Fprintf(w, "semantic rejected %s (invalid deployment-specific field or other difference)\n", path)
		}
	}
	fmt.Fprintf(w, "semantic_matched=%d semantic_checked=%d semantic_explained_differences=%d semantic_unexplained_differences=%d\n",
		matched, len(observations), explained, strictMismatches-explained)
}

const installServerSuffix = "\nserver_explicit=0\ntoken=\"\"\n"

var installServerBlock = regexp.MustCompile(`(?m)^server="[^\r\n]*"` + regexp.QuoteMeta(installServerSuffix))

func installScriptParts(body any, appURL string) (before, after []byte, ok bool) {
	script, ok := body.([]byte)
	if !ok || !bytes.HasPrefix(script, []byte("#!/bin/sh\n")) {
		return nil, nil, false
	}
	matches := installServerBlock.FindAllIndex(script, 2)
	if len(matches) != 1 {
		return nil, nil, false
	}
	start, end := matches[0][0], matches[0][1]
	if !bytes.Equal(script[start:end], []byte(`server="`+appURL+`"`+installServerSuffix)) {
		return nil, nil, false
	}
	return script[:start], script[end:], true
}

func compareInstallScript(pair readPair, referenceURL, candidateURL string) bool {
	leftBefore, leftAfter, leftOK := installScriptParts(pair.reference.body, referenceURL)
	rightBefore, rightAfter, rightOK := installScriptParts(pair.candidate.body, candidateURL)
	return leftOK && rightOK && bytes.Equal(leftBefore, rightBefore) && bytes.Equal(leftAfter, rightAfter)
}

type object = map[string]any

func asObject(value any) object {
	obj, _ := value.(object)
	return obj
}

func mailCallback(body any) (root, data, runtime, callback object) {
	root = asObject(body)
	data = asObject(root["data"])
	runtime = asObject(data["runtime"])
	callback = asObject(runtime["oauthCallbackUrl"])
	return
}

func compareMailOverview(pair readPair, referenceURL, candidateURL string) bool {
	const callbackPath = "/mail/oauth/callback"
	_, _, _, leftCallback := mailCallback(pair.reference.body)
	right, data, runtime, callback := mailCallback(pair.candidate.body)
	if leftCallback["value"] != referenceURL+callbackPath || callback["value"] != candidateURL+callbackPath {
		return false
	}
	right, data, runtime, callback = maps.Clone(right), maps.Clone(data), maps.Clone(runtime), maps.Clone(callback)
	callback["value"] = leftCallback["value"]
	runtime["oauthCallbackUrl"] = callback
	data["runtime"] = runtime
	right["data"] = data
	return reflect.DeepEqual(pair.reference.body, right)
}

func defaultPostgres(body any, expectedDatabase string) (object, []any, int, bool) {
	root := asObject(body)
	rows, _ := root["data"].([]any)
	index := -1
	for i, value := range rows {
		row := asObject(value)
		isDefault, ok := row["isDefault"].(bool)
		if !ok {
			return nil, nil, -1, false
		}
		if !isDefault {
			continue
		}
		name, _ := row["name"].(string)
		if index >= 0 || name == "" || row["dialect"] != "postgres" || row["databaseName"] != expectedDatabase {
			return nil, nil, -1, false
		}
		index = i
	}
	return root, rows, index, index >= 0
}

func compareConnections(pair readPair, referenceDatabase, candidateDatabase string) bool {
	_, _, leftIndex, leftOK := defaultPostgres(pair.reference.body, referenceDatabase)
	right, rows, rightIndex, rightOK := defaultPostgres(pair.candidate.body, candidateDatabase)
	if !leftOK || !rightOK || leftIndex != rightIndex {
		return false
	}
	row := maps.Clone(asObject(rows[rightIndex]))
	row["databaseName"] = referenceDatabase
	rows = slices.Clone(rows)
	rows[rightIndex] = row
	right = maps.Clone(right)
	right["data"] = rows
	return reflect.DeepEqual(pair.reference.body, right)
}

func parseTime(value any) (time.Time, bool) {
	text, ok := value.(string)
	if !ok {
		return time.Time{}, false
	}
	parsed, err := time.Parse(isoMillis, text)
	return parsed, err == nil && parsed.Format(isoMillis) == text
}

func inWindow(t, start, end time.Time) bool {
	return !start.IsZero() && !end.Before(start) &&
		!t.Before(start.Add(-clockTolerance)) && !t.After(end.Add(clockTolerance))
}

func compareIndexingStatus(pair readPair) bool {
	leftData := asObject(asObject(pair.reference.body)["data"])
	right := asObject(pair.candidate.body)
	rightData := asObject(right["data"])
	leftTime, leftOK := parseTime(leftData["observedAt"])
	rightTime, rightOK := parseTime(rightData["observedAt"])
	if !leftOK || !rightOK ||
		!inWindow(leftTime, pair.reference.started, pair.reference.ended) ||
		!inWindow(rightTime, pair.candidate.started, pair.candidate.ended) {
		return false
	}
	right, rightData = maps.Clone(right), maps.Clone(rightData)
	rightData["observedAt"] = leftData["observedAt"]
	right["data"] = rightData
	return reflect.DeepEqual(pair.reference.body, right)
}

var (
	referenceToken = regexp.MustCompile(`^[a-zA-Z0-9]{32}$`)
	candidateToken = regexp.MustCompile(`^[A-Z2-7]{32}$`)
)

func numericSessionID(id string) bool {
	n, err := strconv.ParseUint(id, 10, 53)
	return err == nil && n > 0 && strconv.FormatUint(n, 10) == id
}

func currentSession(get, login readSample, username string, ttl time.Duration, tokenPattern *regexp.Regexp) (object, bool) {
	loggedIn := asObject(login.body)
	loginUser := asObject(loggedIn["user"])
	token, _ := loggedIn["token"].(string)
	userID, _ := loginUser["id"].(string)
	current := asObject(get.body)
	user := asObject(current["user"])
	session := asObject(current["session"])
	id, _ := session["id"].(string)
	if login.status != http.StatusOK || !tokenPattern.MatchString(token) || userID == "" ||
		loginUser["username"] != username || user["username"] != username || user["id"] != userID ||
		!numericSessionID(id) || session["userId"] != userID || session["token"] != token {
		return nil, false
	}
	created, createdOK := parseTime(session["createdAt"])
	updated, updatedOK := parseTime(session["updatedAt"])
	expires, expiresOK := parseTime(session["expiresAt"])
	if !createdOK || !updatedOK || !expiresOK || updated.Before(created) ||
		!expires.After(updated) || !expires.After(get.ended) ||
		!inWindow(created, login.started, login.ended) || !inWindow(updated, login.started, login.ended) ||
		!inWindow(expires.Add(-ttl), login.started, login.ended) ||
		!inWindow(expires.Add(-ttl), created, created) {
		return nil, false
	}
	return session, true
}

func currentSessionIndex(list readSample, current object) (int, bool) {
	expires, _ := parseTime(current["expiresAt"])
	if !expires.After(list.ended) {
		return -1, false
	}
	rows, _ := list.body.([]any)
	ids := make(map[string]bool, len(rows))
	tokens := make(map[string]bool, len(rows))
	index := -1
	for i, value := range rows {
		row := asObject(value)
		id, _ := row["id"].(string)
		token, _ := row["token"].(string)
		if id == "" || token == "" || ids[id] || tokens[token] || row["userId"] != current["userId"] {
			return -1, false
		}
		ids[id], tokens[token] = true, true
		if token == current["token"] {
			if !reflect.DeepEqual(row, current) {
				return -1, false
			}
			index = i
		}
	}
	return index, index >= 0
}

func withCurrentSessionValues(candidate, reference object) object {
	projected := maps.Clone(candidate)
	projected["id"] = reference["id"]
	projected["token"] = reference["token"]
	projected["createdAt"] = reference["createdAt"]
	projected["updatedAt"] = reference["updatedAt"]
	projected["expiresAt"] = reference["expiresAt"]
	return projected
}

func compareSessions(get, list readPair, reference, candidate semanticFacts, username string, ttl time.Duration) (bool, bool) {
	if !get.ok() || !list.ok() {
		return false, false
	}
	left, leftOK := currentSession(get.reference, reference.login, username, ttl, referenceToken)
	right, rightOK := currentSession(get.candidate, candidate.login, username, ttl, candidateToken)
	if !leftOK || !rightOK || left["token"] == right["token"] || left["userId"] != right["userId"] {
		return false, false
	}
	leftIndex, leftFound := currentSessionIndex(list.reference, left)
	rightIndex, rightFound := currentSessionIndex(list.candidate, right)
	if !leftFound || !rightFound {
		return false, false
	}
	projectedGet := maps.Clone(asObject(get.candidate.body))
	projectedSession := withCurrentSessionValues(right, left)
	projectedGet["session"] = projectedSession
	getMatch := reflect.DeepEqual(get.reference.body, projectedGet)
	projectedList := slices.Clone(list.candidate.body.([]any))
	projectedList[rightIndex] = projectedSession
	return getMatch, leftIndex == rightIndex && reflect.DeepEqual(list.reference.body, projectedList)
}
