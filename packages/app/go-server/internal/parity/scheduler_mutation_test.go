package parity

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

const schedulerPlugin = "@nocobase/app-plugin-scheduler"

func TestPostgresSchedulerMutationParity(t *testing.T) {
	original, native, password := postgresMutationPair(t)
	requirePairedPlugin(t, os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST"), schedulerPlugin)
	var want, got map[string]record
	t.Run("original", func(t *testing.T) { want = exerciseSchedulerMutations(t, original, password) })
	t.Run("native", func(t *testing.T) { got = exerciseSchedulerMutations(t, native, password) })
	if want == nil || got == nil {
		return
	}
	if len(got) != len(want) {
		t.Error("scheduler scenarios returned different numbers of observations")
	}
	for step, expected := range want {
		actual := got[step]
		if reflect.DeepEqual(expected, actual) {
			continue
		}
		var fields []string
		if expected["error"] != nil && actual["error"] != nil {
			expected, actual = mutationObject(t, expected, "error"), mutationObject(t, actual, "error")
		}
		for field, value := range expected {
			if !reflect.DeepEqual(value, actual[field]) {
				fields = append(fields, field)
			}
		}
		for field := range actual {
			if _, exists := expected[field]; !exists {
				fields = append(fields, field)
			}
		}
		slices.Sort(fields)
		t.Errorf("%s: scheduler response differs in %v", step, fields)
	}
}

func exerciseSchedulerMutations(t *testing.T, admin testApp, password string) map[string]record {
	t.Helper()
	const listPath = "scheduler/schedules?pageSize=100&visibility=system"
	const configPath = "scheduler/config"
	const setsPath = "authorization/permissionSets"
	observations := make(map[string]record)
	call := func(app testApp, step, method, path string, payload record, status int) record {
		t.Helper()
		return mutationRequest(t, app, step, method, path, payload, "", "", status)
	}
	signIn := func(app testApp, name string) {
		t.Helper()
		call(app, "sign in "+name, http.MethodPost, "auth/sign-in/username", record{"username": name, "password": password}, http.StatusOK)
	}
	signIn(admin, "parityroot")
	create := func(step, path string, payload record) record {
		t.Helper()
		key := fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString())
		return mutationRequest(t, admin, step, http.MethodPost, path, payload, key, "", http.StatusCreated)
	}
	newUser := func(action string) testApp {
		t.Helper()
		name := "scheduler" + action
		user := mutationObject(t, create("create "+name, "users", record{
			"username": name, "name": name, "email": name + "@example.test", "password": password,
		}), "data")
		create("create "+action+" permission set", setsPath, record{"key": name, "grants": []record{{
			"resource": record{"type": "resource", "id": "scheduler.schedules"}, "actions": []record{{"action": action}},
		}}})
		call(admin, "assign "+action+" permission set", http.MethodPost, setsPath+"/"+name+"/assignments", record{
			"subject": record{"type": "user", "id": mutationString(t, user, "id")},
		}, http.StatusCreated)
		app := newTestApp(t, admin.url)
		signIn(app, name)
		return app
	}
	reader, manager := newUser("read"), newUser("manage")
	anonymous := newTestApp(t, admin.url)
	refuse := func(app testApp, step, method, path string, payload record, status int, domain, reason string) record {
		t.Helper()
		body := call(app, step, method, path, payload, status)
		problem := mutationObject(t, body, "error")
		if problem["code"] != float64(status) || problem["reason"] != reason || problem["domain"] != domain || problem["requestId"] != mutationRequestID {
			t.Errorf("%s: unexpected structured HTTP error", step)
		}
		mutationString(t, problem, "message")
		observations[step] = body
		return problem
	}
	readList := func(app testApp, step string, canManage bool) (record, record) {
		t.Helper()
		body := call(app, step, http.MethodGet, listPath, nil, http.StatusOK)
		meta := mutationObject(t, body, "meta")
		if meta["canManage"] != canManage {
			t.Errorf("%s: unexpected schedule management permission", step)
		}
		return body, mutationObject(t, mutationObject(t, meta, "jobs"), "settings")
	}
	compareSettings := func(step string, settings record, days, max int, stored, editable bool, revision string) {
		t.Helper()
		if mutationString(t, settings, "revision") != revision {
			t.Errorf("%s: unexpected settings revision", step)
		}
		for field, value := range map[string]int{"retentionDays": days, "maxOccurrencesPerSchedule": max} {
			item := mutationObject(t, settings, field)
			source := "default"
			if stored {
				source = "store"
			}
			if item["value"] != float64(value) || item["source"] != source || item["stored"] != stored || item["editable"] != editable {
				t.Errorf("%s: unexpected %s setting", step, field)
			}
			if !editable && item["readonlyReason"] != "permission" {
				t.Errorf("%s: missing readonly reason for %s", step, field)
			}
		}
		auto := mutationObject(t, settings, "autoPrune")
		if auto["value"] != true || auto["stored"] != false || auto["editable"] != false || auto["readonlyReason"] != "notWritable" {
			t.Errorf("%s: unexpected autoPrune setting", step)
		}
		stable := make(record, len(settings))
		for name, value := range settings {
			stable[name] = value
		}
		// Revisions are opaque. Their changes, reuse, and conflict metadata are checked against live reads.
		stable["revision"] = "<revision>"
		observations[step] = stable
	}

	list, baseline := readList(admin, "initial admin list", true)
	initial := mutationString(t, baseline, "revision")
	compareSettings("initial admin settings", baseline, 90, 1000, false, true, initial)
	_, readerBaseline := readList(reader, "reader list", false)
	compareSettings("initial reader settings", readerBaseline, 90, 1000, false, false, initial)
	rows, ok := list["data"].([]any)
	if !ok {
		t.Fatal("expected schedule list")
	}
	var prune record
	for _, row := range rows {
		job, ok := row.(record)
		if ok && job["scope"] == schedulerPlugin && job["jobName"] == "prune-occurrences" {
			if prune != nil {
				t.Fatal("duplicate shipped scheduler cleanup job")
			}
			prune = job
		}
	}
	if prune == nil {
		t.Fatal("missing shipped scheduler cleanup job")
	}
	id := mutationString(t, prune, "id")
	path := "scheduler/schedules/" + url.PathEscape(id)
	readSchedule := func(app testApp, step string) record {
		t.Helper()
		data := mutationObject(t, call(app, step, http.MethodGet, path, nil, http.StatusOK), "data")
		if data["id"] != id || data["enabled"] != true || data["scheduleStatus"] != "active" || data["lifecycleState"] != "active" ||
			data["pausable"] != false || data["manualTrigger"] != false || data["running"] != false || data["runCount"] != float64(0) || data["succeededCount"] != float64(0) {
			t.Errorf("%s: unexpected cleanup job capabilities or run state", step)
		}
		return data
	}
	before := readSchedule(reader, "read shipped cleanup schedule")
	observations["shipped cleanup schedule"] = record{"data": before}
	readHistory := func(step string) record {
		t.Helper()
		body := call(reader, step, http.MethodGet, path+"/occurrences?triggerType=manual", nil, http.StatusOK)
		if rows, ok := body["data"].([]any); !ok || len(rows) != 0 {
			t.Errorf("%s: expected empty manual-run history", step)
		}
		observations[step] = body
		return body
	}
	readHistory("initial manual-run history")

	refuse(anonymous, "anonymous schedule read", http.MethodGet, path, nil, http.StatusUnauthorized, "authentication", "AUTHENTICATION_REQUIRED")
	refuse(anonymous, "anonymous config write", http.MethodPatch, configPath, record{}, http.StatusUnauthorized, "authentication", "AUTHENTICATION_REQUIRED")
	refuse(manager, "manage grant does not confer read", http.MethodGet, path, nil, http.StatusForbidden, "scheduler", "SCHEDULE_ACCESS_REQUIRED")
	refuse(reader, "read grant does not confer manage", http.MethodPatch, configPath, record{"retentionDays": 17}, http.StatusForbidden, "scheduler", "SCHEDULE_MANAGE_REQUIRED")
	refuse(reader, "permission checked before job lookup", http.MethodPost, "scheduler/schedules/scheduler-parity-missing/disable", nil, http.StatusForbidden, "scheduler", "SCHEDULE_MANAGE_REQUIRED")
	refuse(reader, "reader cannot trigger shipped job", http.MethodPost, path+"/run", nil, http.StatusForbidden, "scheduler", "SCHEDULE_MANAGE_REQUIRED")
	refuse(manager, "manager cannot disable shipped job", http.MethodPost, path+"/disable", nil, http.StatusForbidden, "scheduler", "SCHEDULE_OPERATION_DISABLED")
	refuse(manager, "manager cannot enable shipped job", http.MethodPost, path+"/enable", nil, http.StatusForbidden, "scheduler", "SCHEDULE_OPERATION_DISABLED")
	refuse(manager, "manager cannot trigger shipped job", http.MethodPost, path+"/run", nil, http.StatusForbidden, "scheduler", "SCHEDULE_OPERATION_DISABLED")
	refuse(manager, "missing schedule", http.MethodPost, "scheduler/schedules/scheduler-parity-missing/run", nil, http.StatusNotFound, "scheduler", "SCHEDULE_NOT_FOUND")
	refuse(manager, "missing run retry", http.MethodPost, "scheduler/occurrences/scheduler-parity-missing/retry", nil, http.StatusNotFound, "scheduler", "OCCURRENCE_NOT_FOUND")
	if after := readSchedule(reader, "read shipped job after refused operations"); !reflect.DeepEqual(before, after) {
		t.Error("refused operations changed the shipped schedule")
	}
	readHistory("manual-run history after refusals")

	for _, invalid := range []struct {
		step string
		body record
	}{
		{"missing revision", record{"retentionDays": 17}},
		{"multiple invalid settings", record{"revision": "", "retentionDays": 0, "maxOccurrencesPerSchedule": 100.5, "autoPrune": false}},
		{"invalid restore list", record{"revision": initial, "restore": []string{"retentionDays", "autoPrune"}}},
		{"setting above limit", record{"revision": initial, "maxOccurrencesPerSchedule": 50001}},
	} {
		refuse(manager, invalid.step, http.MethodPatch, configPath, invalid.body, http.StatusBadRequest, "app", "INVALID_INPUT")
	}
	refuse(manager, "cannot restore and set fields", http.MethodPatch, configPath, record{
		"revision": initial, "retentionDays": 17, "maxOccurrencesPerSchedule": 120,
		"restore": []string{"maxOccurrencesPerSchedule", "retentionDays", "maxOccurrencesPerSchedule"},
	}, http.StatusBadRequest, "scheduler", "INVALID_SETTINGS")
	_, unmodified := readList(admin, "read after config refusals", true)
	compareSettings("config refusals preserve settings", unmodified, 90, 1000, false, true, initial)

	update := func(step string, payload record) record {
		t.Helper()
		data := mutationObject(t, call(manager, step, http.MethodPatch, configPath, payload, http.StatusOK), "data")
		if data["takesEffect"] != "now" {
			t.Errorf("%s: expected settings to take effect immediately", step)
		}
		observations[step] = record{"takesEffect": data["takesEffect"]}
		return mutationObject(t, data, "settings")
	}
	changed := update("save settings with manage-only grant", record{"revision": initial, "retentionDays": 17, "maxOccurrencesPerSchedule": 120})
	current := mutationString(t, changed, "revision")
	if current == initial {
		t.Error("saving settings did not advance the revision")
	}
	compareSettings("saved settings response", changed, 17, 120, true, true, current)
	_, persisted := readList(reader, "read committed settings", false)
	compareSettings("saved settings readback", persisted, 17, 120, true, false, current)

	stale := refuse(manager, "stale settings update", http.MethodPatch, configPath, record{
		"revision": initial, "retentionDays": 18, "maxOccurrencesPerSchedule": 121,
	}, http.StatusConflict, "config", "CONFIG_REVISION_CONFLICT")
	metadata := mutationObject(t, stale, "metadata")
	if metadata["current"] != current {
		t.Error("stale write did not return the current settings revision")
	}
	metadata["current"] = "<current revision>"
	_, afterStale := readList(admin, "read settings after stale write", true)
	compareSettings("stale write preserves settings", afterStale, 17, 120, true, true, current)

	restored := update("restore settings", record{"revision": current, "restore": true})
	restoredRevision := mutationString(t, restored, "revision")
	if restoredRevision == current {
		t.Error("restoring settings did not advance the revision")
	}
	compareSettings("restored settings response", restored, 90, 1000, false, true, restoredRevision)
	_, restoredReadback := readList(admin, "read restored settings", true)
	compareSettings("restored settings readback", restoredReadback, 90, 1000, false, true, restoredRevision)
	return observations
}
