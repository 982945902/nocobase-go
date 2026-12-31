package main

import (
	"bytes"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

const referenceApp = "http://127.0.0.1:1101/main"
const candidateApp = "http://127.0.0.1:1102/main"

func TestInstallerSemanticComparison(t *testing.T) {
	script := func(appURL, last string) []byte {
		return []byte("#!/bin/sh\n" + `server="` + appURL + `"` + installServerSuffix + "server=\"${server%/}\"\n" + last)
	}
	left := readSample{body: script(referenceApp, "run\n")}
	for _, tc := range []struct {
		name string
		body any
		want bool
	}{
		{"expected fallback", script(candidateApp, "run\n"), true},
		{"wrong origin", script(referenceApp, "run\n"), false},
		{"wrong base path", script(candidateApp+"/extra", "run\n"), false},
		{"unrelated URL", script(candidateApp, "curl "+candidateApp+"\n"), false},
		{"duplicate fallback", script(candidateApp, `server="`+candidateApp+`"`+installServerSuffix+"run\n"), false},
		{"missing fallback", []byte("#!/bin/sh\nrun\n"), false},
		{"JSON instead of script", string(script(candidateApp, "run\n")), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pair := readPair{left, readSample{body: tc.body}}
			if got := compareInstallScript(pair, referenceApp, candidateApp); got != tc.want {
				t.Errorf("match = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestMailSemanticComparison(t *testing.T) {
	mail := func(callback any, source string) readSample {
		return readSample{body: object{"data": object{"runtime": object{"oauthCallbackUrl": object{"value": callback, "source": source}}}}}
	}
	left := mail(referenceApp+"/mail/oauth/callback", "default")
	for _, tc := range []struct {
		name, source string
		callback     any
		want         bool
	}{
		{"expected callback", "default", candidateApp + "/mail/oauth/callback", true},
		{"wrong origin", "default", referenceApp + "/mail/oauth/callback", false},
		{"wrong path", "default", candidateApp + "/oauth/callback", false},
		{"query added", "default", candidateApp + "/mail/oauth/callback?x=1", false},
		{"other setting change", "override", candidateApp + "/mail/oauth/callback", false},
		{"wrong value type", "default", []any{candidateApp + "/mail/oauth/callback"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pair := readPair{left, mail(tc.callback, tc.source)}
			if got := compareMailOverview(pair, referenceApp, candidateApp); got != tc.want {
				t.Errorf("match = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestConnectionsSemanticComparison(t *testing.T) {
	connection := func(name, dialect string, isDefault bool, database any) object {
		return object{"name": name, "dialect": dialect, "isDefault": isDefault, "databaseName": database}
	}
	connections := func(rows ...any) readSample {
		return readSample{body: object{"data": rows, "meta": object{"total": len(rows)}}}
	}
	leftDefault := connection("main", "postgres", true, "fixture_left")
	rightDefault := connection("main", "postgres", true, "fixture_right")
	shared := connection("second", "postgres", false, "shared")
	left := connections(leftDefault, shared)
	for _, tc := range []struct {
		name  string
		right readSample
		want  bool
	}{
		{"expected default database", connections(rightDefault, shared), true},
		{"wrong database", connections(leftDefault, shared), false},
		{"wrong dialect", connections(connection("main", "oracle", true, "fixture_right"), shared), false},
		{"secondary database change", connections(rightDefault, connection("second", "postgres", false, "fixture_right")), false},
		{"duplicate default", connections(rightDefault, rightDefault), false},
		{"changed order", connections(shared, rightDefault), false},
		{"missing default", connections(shared), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pair := readPair{left, tc.right}
			if got := compareConnections(pair, "fixture_left", "fixture_right"); got != tc.want {
				t.Errorf("match = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestIndexingSemanticComparison(t *testing.T) {
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	status := func(start time.Time, observed any, availability string) readSample {
		return readSample{started: start, ended: start.Add(time.Second), body: object{
			"data": object{"observedAt": observed, "availability": availability},
		}}
	}
	left := status(start, start.Format(isoMillis), "disabled")
	rightStart := start.Add(10 * time.Second)
	for _, tc := range []struct {
		name, availability string
		observed           any
		want               bool
	}{
		{"inside request", "disabled", rightStart.Format(isoMillis), true},
		{"bounded skew", "disabled", rightStart.Add(-clockTolerance).Format(isoMillis), true},
		{"stale", "disabled", start.Format(isoMillis), false},
		{"future", "disabled", rightStart.Add(time.Minute).Format(isoMillis), false},
		{"wrong format", "disabled", rightStart.Format(time.RFC3339), false},
		{"other field change", "ready", rightStart.Format(isoMillis), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pair := readPair{left, status(rightStart, tc.observed, tc.availability)}
			if got := compareIndexingStatus(pair); got != tc.want {
				t.Errorf("match = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestSessionSemanticComparison(t *testing.T) {
	const ttl = 7 * 24 * time.Hour
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	type fixture struct {
		login, get, list readSample
		current, listed object
	}
	newFixture := func(start time.Time, id, token string) fixture {
		user := object{"id": "fixture-user", "username": "fixture-admin"}
		current := object{
			"id": id, "userId": user["id"], "token": token, "ipAddress": "127.0.0.1",
			"createdAt": start.Format(isoMillis), "updatedAt": start.Format(isoMillis), "expiresAt": start.Add(ttl).Format(isoMillis),
		}
		listed := maps.Clone(current)
		return fixture{
			login:   readSample{http.StatusOK, object{"token": token, "user": maps.Clone(user)}, start, start.Add(time.Second)},
			get:     readSample{http.StatusOK, object{"user": user, "session": current}, start.Add(time.Second), start.Add(2 * time.Second)},
			list:    readSample{http.StatusOK, []any{listed}, start.Add(2 * time.Second), start.Add(3 * time.Second)},
			current: current,
			listed:  listed,
		}
	}
	for _, tc := range []struct {
		name              string
		change            func(*fixture)
		wantGet, wantList bool
	}{
		{"consistent fresh login", func(*fixture) {}, true, true},
		{"login token mismatch", func(f *fixture) { asObject(f.login.body)["token"] = strings.Repeat("E", 32) }, false, false},
		{"wrong token alphabet", func(f *fixture) {
			token := strings.Repeat("z", 32)
			asObject(f.login.body)["token"], f.current["token"], f.listed["token"] = token, token, token
		}, false, false},
		{"get user mismatch", func(f *fixture) { asObject(asObject(f.get.body)["user"])["id"] = "another-user" }, false, false},
		{"list session ID mismatch", func(f *fixture) { f.listed["id"] = "302" }, false, false},
		{"invalid session ID", func(f *fixture) { f.current["id"], f.listed["id"] = "00042", "00042" }, false, false},
		{"duplicate list token", func(f *fixture) { f.list.body = []any{f.listed, f.listed} }, false, false},
		{"list request mismatch", func(f *fixture) { f.list.status = http.StatusForbidden }, false, false},
		{"missing list entry", func(f *fixture) { f.list.body = []any{} }, false, false},
		{"wrong session lifetime", func(f *fixture) {
			expiration := f.login.started.Add(time.Hour).Format(isoMillis)
			f.current["expiresAt"], f.listed["expiresAt"] = expiration, expiration
		}, false, false},
		{"stale session timestamps", func(f *fixture) {
			for _, item := range []object{f.current, f.listed} {
				item["createdAt"] = f.login.started.Add(-time.Hour).Format(isoMillis)
				item["updatedAt"] = item["createdAt"]
				item["expiresAt"] = f.login.started.Add(ttl - time.Hour).Format(isoMillis)
			}
		}, false, false},
		{"list timestamp mismatch", func(f *fixture) { f.listed["updatedAt"] = f.login.ended.Format(isoMillis) }, false, false},
		{"unrelated session field", func(f *fixture) { f.current["ipAddress"], f.listed["ipAddress"] = "changed", "changed" }, false, false},
		{"additional list entry", func(f *fixture) {
			extra := maps.Clone(f.listed)
			extra["id"], extra["token"] = "490", strings.Repeat("G", 32)
			f.list.body = []any{extra, f.listed}
		}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			left := newFixture(start, "100", strings.Repeat("b", 32))
			right := newFixture(start.Add(8*time.Second), "300", strings.Repeat("A", 32))
			tc.change(&right)
			getPair := readPair{left.get, right.get}
			before := differences(getPair.reference.body, getPair.candidate.body)
			gotGet, gotList := compareSessions(getPair, readPair{left.list, right.list},
				semanticFacts{login: left.login}, semanticFacts{login: right.login}, "fixture-admin", ttl)
			if gotGet != tc.wantGet || gotList != tc.wantList {
				t.Errorf("get/list = %t/%t, want %t/%t", gotGet, gotList, tc.wantGet, tc.wantList)
			}
			if !reflect.DeepEqual(before, differences(getPair.reference.body, getPair.candidate.body)) {
				t.Error("semantic comparison mutated the strict field paths")
			}
		})
	}
}

func TestSemanticReportLeavesUnknownDifferencesUnexplained(t *testing.T) {
	left := readSample{status: http.StatusOK, body: []byte("#!/bin/sh\n" + `server="` + referenceApp + `"` + installServerSuffix)}
	right := readSample{status: http.StatusOK, body: []byte("#!/bin/sh\n" + `server="` + candidateApp + `"` + installServerSuffix)}
	var out bytes.Buffer
	reportSemantic(&out, map[string]readPair{installPath: {left, right}},
		semanticFacts{appURL: referenceApp}, semanticFacts{appURL: candidateApp}, "fixture-admin", time.Hour, 2)
	report := out.String()
	if !strings.Contains(report, "semantic_explained_differences=1 semantic_unexplained_differences=1") {
		t.Error("semantic report did not account for the unmatched strict difference")
	}
	if strings.Contains(report, referenceApp) || strings.Contains(report, candidateApp) {
		t.Error("semantic report disclosed a response value")
	}
}
