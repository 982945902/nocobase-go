package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var exampleEpoch = time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)

func exampleSample(at time.Time, body any) readSample {
	return readSample{status: http.StatusOK, body: body, started: at, ended: at.Add(time.Second)}
}

func exampleData(sample readSample) object {
	return asObject(asObject(sample.body)["data"])
}

func exampleLogin(at time.Time) readSample {
	return exampleSample(at, object{"user": object{"id": "private-fixture-owner", "username": "fixture-admin"}})
}

func TestServiceExampleRequiresObservedStartup(t *testing.T) {
	fixture := func(at time.Time) (readSample, semanticFacts) {
		return exampleSample(at.Add(10*time.Second), object{"data": object{
			"service": "@nocobase/app-plugin-service-provider-example", "status": "ready", "startedAt": at.Add(-time.Second).Format(isoMillis),
		}}), semanticFacts{login: exampleLogin(at)}
	}
	for _, test := range []struct {
		name   string
		change func(readSample, *semanticFacts)
	}{
		{name: "different startup times"},
		{name: "stale", change: func(sample readSample, _ *semanticFacts) { exampleData(sample)["startedAt"] = exampleEpoch.Add(-time.Hour).Format(isoMillis) }},
		{name: "after login", change: func(sample readSample, facts *semanticFacts) { exampleData(sample)["startedAt"] = facts.login.ended.Add(5 * time.Second).Format(isoMillis) }},
		{name: "unobserved login", change: func(_ readSample, facts *semanticFacts) { facts.login = readSample{} }},
		{name: "wrong status", change: func(sample readSample, _ *semanticFacts) { exampleData(sample)["status"] = "running" }},
		{name: "missing timestamp", change: func(sample readSample, _ *semanticFacts) { delete(exampleData(sample), "startedAt") }},
		{name: "extra change", change: func(sample readSample, _ *semanticFacts) { asObject(sample.body)["meta"] = object{"extra": true} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			left, ref := fixture(exampleEpoch)
			right, native := fixture(exampleEpoch.Add(3 * time.Second))
			if test.change != nil {
				test.change(right, &native)
			}
			if got := compareServiceStatus(readPair{left, right}, ref, native); got != (test.change == nil) {
				t.Fatalf("service semantic match = %v", got)
			}
		})
	}
}

func TestRealtimeExampleSnapshotsRequireSharedFreshZero(t *testing.T) {
	fixture := func(at time.Time) (readSample, readSample, semanticFacts) {
		readAt := at.Add(3 * time.Second)
		snapshot := func() object {
			return object{"data": object{"value": json.Number("0"), "updatedAt": readAt.Format(isoMillis)}}
		}
		return exampleSample(readAt, snapshot()), exampleSample(readAt.Add(3*time.Second), snapshot()), semanticFacts{login: exampleLogin(at)}
	}
	for _, test := range []struct {
		name   string
		change func(*readSample, *readSample)
		want   [2]bool
	}{
		{name: "shared fresh snapshot", want: [2]bool{true, true}},
		{name: "different timestamp", change: func(_, personal *readSample) { exampleData(*personal)["updatedAt"] = personal.started.Format(isoMillis) }},
		{name: "stale shared timestamp", change: func(counter, personal *readSample) {
			for _, sample := range []readSample{*counter, *personal} {
				exampleData(sample)["updatedAt"] = counter.started.Add(-time.Minute).Format(isoMillis)
			}
		}},
		{name: "mutated counter", change: func(counter, _ *readSample) { exampleData(*counter)["value"] = json.Number("1") }},
		{name: "missing companion", change: func(_, personal *readSample) { *personal = readSample{} }},
		{name: "out of order companion", change: func(counter, personal *readSample) { personal.started = counter.started }},
		{name: "extra counter field", change: func(counter, _ *readSample) { exampleData(*counter)["other"] = true }, want: [2]bool{false, true}},
		{name: "extra personal field", change: func(_, personal *readSample) { exampleData(*personal)["other"] = true }, want: [2]bool{true, false}},
	} {
		t.Run(test.name, func(t *testing.T) {
			lc, lp, ref := fixture(exampleEpoch)
			rc, rp, native := fixture(exampleEpoch.Add(5 * time.Second))
			if test.change != nil {
				test.change(&rc, &rp)
			}
			counter, personal := compareRealtimeSnapshots(readPair{lc, rc}, readPair{lp, rp}, ref, native)
			if got := [2]bool{counter, personal}; got != test.want {
				t.Fatalf("snapshot semantic matches = %v, want %v", got, test.want)
			}
		})
	}
}

const (
	leftRoomID  = "e7191603-d6b4-494f-b1a9-64b3a9319c5d"
	rightRoomID = "3c9425fa-f56f-432e-8cd7-864868503227"
)

func exampleRoomError(code int, status, reason string) object {
	return object{"error": object{"code": json.Number(fmt.Sprint(code)), "status": status, "reason": reason, "domain": "realtimeExample"}}
}

func exampleRoomState(at time.Time, id string) readSample {
	return exampleSample(at, object{"data": object{"userId": "private-fixture-owner", "room": object{"id": id, "allowed": false}}})
}

func TestRealtimeExampleStateRequiresOwnerAndRoomLookup(t *testing.T) {
	fixture := func(at time.Time, id string) (readSample, semanticFacts) {
		state := exampleRoomState(at.Add(3*time.Second), id)
		own := exampleSample(at.Add(5*time.Second), exampleRoomError(403, "PERMISSION_DENIED", "ROOM_FORBIDDEN"))
		unknown := exampleSample(at.Add(7*time.Second), exampleRoomError(404, "NOT_FOUND", "ROOM_NOT_FOUND"))
		own.status, unknown.status = http.StatusForbidden, http.StatusNotFound
		return state, semanticFacts{login: exampleLogin(at), realtimeRoom: realtimeRoomEvidence{id: id, own: own, unknown: unknown}}
	}
	for _, test := range []struct {
		name   string
		change func(readSample, *semanticFacts)
	}{
		{name: "independent owned rooms"},
		{name: "wrong owner", change: func(sample readSample, _ *semanticFacts) { exampleData(sample)["userId"] = "another-user" }},
		{name: "mapped to other fixture account", change: func(sample readSample, native *semanticFacts) {
			exampleData(sample)["userId"] = "another-user"
			asObject(asObject(native.login.body)["user"])["id"] = "another-user"
		}},
		{name: "wrong UUID version", change: func(sample readSample, native *semanticFacts) {
			room, _ := roomState(sample)
			id := "3c9425fa-f56f-132e-8cd7-864868503227"
			room["id"], native.realtimeRoom.id = id, id
		}},
		{name: "changed room policy", change: func(sample readSample, _ *semanticFacts) {
			room, _ := roomState(sample)
			room["allowed"] = true
		}},
		{name: "different probed room", change: func(_ readSample, native *semanticFacts) { native.realtimeRoom.id = leftRoomID }},
		{name: "generic 403", change: func(_ readSample, native *semanticFacts) { native.realtimeRoom.own.body = exampleRoomError(403, "PERMISSION_DENIED", "FORBIDDEN") }},
		{name: "unknown room also denied", change: func(_ readSample, native *semanticFacts) {
			native.realtimeRoom.unknown.status = http.StatusForbidden
			native.realtimeRoom.unknown.body = native.realtimeRoom.own.body
		}},
		{name: "missing probe", change: func(_ readSample, native *semanticFacts) { native.realtimeRoom.own = readSample{} }},
		{name: "stale probe", change: func(_ readSample, native *semanticFacts) { native.realtimeRoom.unknown.ended = native.realtimeRoom.unknown.ended.Add(time.Hour) }},
		{name: "extra room field", change: func(sample readSample, _ *semanticFacts) {
			room, _ := roomState(sample)
			room["other"] = true
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			left, ref := fixture(exampleEpoch, leftRoomID)
			right, native := fixture(exampleEpoch.Add(time.Second), rightRoomID)
			if test.change != nil {
				test.change(right, &native)
			}
			pair := readPair{left, right}
			if got := compareRealtimeState(pair, ref, native, "fixture-admin"); got != (test.change == nil) {
				t.Fatalf("state semantic match = %v", got)
			}
			if test.change == nil {
				var out bytes.Buffer
				reportSemantic(&out, map[string]readPair{realtimeStatePath: pair}, ref, native, "fixture-admin", time.Hour, 2)
				if !strings.Contains(out.String(), "semantic_explained_differences=1 semantic_unexplained_differences=1") {
					t.Fatal("room evidence changed strict mismatch accounting")
				}
				for _, private := range []string{leftRoomID, rightRoomID, unknownRoomID, "private-fixture-owner"} {
					if strings.Contains(out.String(), private) {
						t.Fatal("semantic report disclosed a private identifier")
					}
				}
			}
		})
	}
}

func TestRealtimeRoomEvidenceProbesOwnAndUnknownRooms(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case appBasePath + realtimeRoomPath + leftRoomID:
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(exampleRoomError(403, "PERMISSION_DENIED", "ROOM_FORBIDDEN"))
		case appBasePath + realtimeRoomPath + unknownRoomID:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(exampleRoomError(404, "NOT_FOUND", "ROOM_NOT_FOUND"))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	at := time.Now().Add(-5 * time.Second)
	d := deployment{origin: server.URL, client: server.Client(), login: exampleLogin(at)}
	state := exampleRoomState(at.Add(2*time.Second), leftRoomID)
	evidence := d.observeRealtimeRoom(state, "fixture-admin")
	if !validateRoom(state, semanticFacts{login: d.login, realtimeRoom: evidence}, "fixture-admin") {
		t.Fatal("read-only companion probes did not validate the room")
	}
}

func TestJobsExampleRequiresProvenHeartbeatOccurrence(t *testing.T) {
	const revision = "1234567890abcdeffedcba0987654321"
	fixture := func(at time.Time, native bool) (readSample, semanticFacts) {
		planned := at.Add(-time.Second)
		jobID := fmt.Sprintf("heartbeat:%d", planned.UnixMilli())
		facts := semanticFacts{login: exampleLogin(at)}
		if native {
			id := sha256.Sum256([]byte("main\x00@nocobase/app-plugin-jobs-example\x00heartbeat"))
			occurrence := sha256.Sum256(fmt.Appendf(nil, "%x\x00heartbeat\x00%s:%d", id, revision, planned.UnixMilli()))
			jobID = fmt.Sprintf("%x", occurrence[:16])
			facts.jobsRuleRevision = revision
		}
		run := object{"jobId": jobID, "scheduledAt": planned.Format(isoMillis), "runAt": at.Format(isoMillis), "outcome": "succeeded"}
		rows := []any{
			object{"name": "heartbeat", "state": "active", "builtIn": true, "options": object{"every": json.Number("60000")},
				"nextRunAt": planned.Add(time.Minute).Format(isoMillis), "firings": json.Number("1"), "runs": []any{run}},
			object{"name": "interval", "state": "stopped"}, object{"name": "limited", "state": "stopped"}, object{"name": "cron", "state": "stopped"},
		}
		return exampleSample(at.Add(4*time.Second), object{"data": rows, "meta": object{"total": json.Number("4")}}), facts
	}
	for _, test := range []struct {
		name   string
		change func(readPair, *semanticFacts)
	}{
		{name: "native revision and reference timestamp prove both IDs"},
		{name: "HTTP only", change: func(_ readPair, native *semanticFacts) { native.jobsRuleRevision = "" }},
		{name: "other revision", change: func(_ readPair, native *semanticFacts) { native.jobsRuleRevision = strings.Repeat("a", 32) }},
		{name: "random native ID", change: func(pair readPair, _ *semanticFacts) { jobsTestRun(pair.candidate)["jobId"] = strings.Repeat("b", 32) }},
		{name: "wrong reference seed", change: func(pair readPair, _ *semanticFacts) { jobsTestRun(pair.reference)["jobId"] = "heartbeat:123" }},
		{name: "shifted cadence", change: func(pair readPair, _ *semanticFacts) {
			jobsTestHeartbeat(pair.candidate)["nextRunAt"] = exampleEpoch.Add(30 * time.Second).Format(isoMillis)
		}},
		{name: "run before planning", change: func(pair readPair, _ *semanticFacts) {
			jobsTestRun(pair.candidate)["runAt"] = exampleEpoch.Add(-time.Second).Format(isoMillis)
		}},
		{name: "unexpected run outcome", change: func(pair readPair, _ *semanticFacts) { jobsTestRun(pair.candidate)["outcome"] = "failed" }},
		{name: "extra run field", change: func(pair readPair, _ *semanticFacts) { jobsTestRun(pair.candidate)["other"] = true }},
		{name: "different count", change: func(pair readPair, _ *semanticFacts) { jobsTestHeartbeat(pair.candidate)["firings"] = json.Number("2") }},
		{name: "unrelated rule change", change: func(pair readPair, _ *semanticFacts) { asObject(asObject(pair.candidate.body)["data"].([]any)[1])["state"] = "ended" }},
		{name: "metadata change", change: func(pair readPair, _ *semanticFacts) { asObject(asObject(pair.candidate.body)["meta"])["other"] = true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			left, ref := fixture(exampleEpoch, false)
			right, native := fixture(exampleEpoch.Add(5*time.Second), true)
			pair := readPair{left, right}
			if test.change != nil {
				test.change(pair, &native)
			}
			before := differences(left.body, right.body)
			if got := compareJobsRules(pair, ref, native); got != (test.change == nil) {
				t.Fatalf("rules semantic match = %v", got)
			}
			if !reflect.DeepEqual(before, differences(left.body, right.body)) {
				t.Fatal("semantic check mutated the strict comparison inputs")
			}
		})
	}
}

func jobsTestHeartbeat(sample readSample) object {
	return asObject(asObject(sample.body)["data"].([]any)[0])
}

func jobsTestRun(sample readSample) object {
	return asObject(jobsTestHeartbeat(sample)["runs"].([]any)[0])
}

func TestJobsRuleRevisionFileRejectsAmbiguousEvidence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "revision")
	valid := strings.Repeat("a", 32)
	for _, test := range []struct{ input, want string }{
		{valid + "\n", valid}, {valid + "\r\n", valid}, {valid + "\n" + valid + "\n", ""},
		{valid + "\n\n", ""}, {strings.Repeat("a", 4096), ""}, {strings.ToUpper(valid), ""},
	} {
		if err := os.WriteFile(path, []byte(test.input), 0600); err != nil {
			t.Fatal("cannot create fixture evidence file")
		}
		if readJobsRuleRevision(path) != test.want {
			t.Fatal("unexpected result parsing fixture evidence")
		}
	}
}
