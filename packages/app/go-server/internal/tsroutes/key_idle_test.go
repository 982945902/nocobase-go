package tsroutes

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"testing"

	"github.com/evanw/esbuild/pkg/api"

	"nocobase.local/server/internal/moe"
	"nocobase.local/server/internal/script"
)

func TestIdleQueryAdapterRunsUpstreamSweep(t *testing.T) {
	read := func(path string) string {
		t.Helper()
		file, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(file)
	}
	source := read("key_idle.js") + "\n" + read("../../../../plugins/app-plugin-api-keys/server/idle.ts") + `
export function run() {
  const result = {};
  exercise().then(value => Object.assign(result, value), error => { result.error = error.message; });
  return result;
}
async function exercise() {
  const query = idleConnection().query;
  for (const rejected of [
    () => query.selectFrom('user'),
    () => query.selectFrom('apikey').select(['id', 'key']),
    () => query.updateTable('apikey').where('id', '=', 'personal').set({ enabled: false, updatedAt: new Date() }).execute(),
  ]) {
    try { await rejected(); } catch { continue; }
    throw new Error('idle query accepted an unsupported operation');
  }
  const idle = new IdleKeys({ connection: idleConnection, systemKeys: { disableIfIdle, deliverNotices } });
  return await idle.sweep(new Date('2026-01-31T00:00:00.000Z'));
}
`
	code := api.Transform(source, api.TransformOptions{Loader: api.LoaderTS, Format: api.FormatESModule})
	if len(code.Errors) != 0 {
		t.Fatal(code.Errors)
	}
	program, err := (moe.Compiler{}).Compile("idle-fixture.js", string(code.Code), "run")
	if err != nil {
		t.Fatal(err)
	}

	calls := []struct {
		method, payload, result string
	}{
		{"selectSystemKeys", `{}`, `[
			{"identityId":"identity","keyId":"system","ownerId":"owner","remindedAt":"2026-01-15T00:00:00.000Z"},
			{"identityId":"another","keyId":"other-system","ownerId":"owner","remindedAt":null}
		]`},
		{"selectKeys", `{}`, `[
			{"id":"personal","enabled":true,"createdAt":"2026-01-01T00:00:00.000Z","lastRequest":null,"metadata":{"idleDisableDays":14,"idleRemindedAt":"2026-01-15T00:00:00.000Z"}},
			{"id":"other","enabled":true,"createdAt":"2026-01-01T00:00:00.000Z","lastRequest":"2026-01-23T00:00:00.000Z","metadata":{"idleDisableDays":14}},
			{"id":"system","enabled":true,"createdAt":"2026-01-01T00:00:00.000Z","lastRequest":null,"expiresAt":"2026-02-01T00:00:00.000Z","metadata":{"idleDisableDays":14}},
			{"id":"other-system","enabled":true,"createdAt":"2026-01-23T00:00:00.000Z","lastRequest":null,"metadata":{"idleDisableDays":14}}
		]`},
		{"updateKey", `{"key":{"id":"personal","createdAt":"2026-01-01T00:00:00.000Z","lastRequest":null},"updatedAt":"2026-01-31T00:00:00.000Z"}`, `{"updatedCount":1}`},
		{"updateKey", `{"key":{"id":"other","createdAt":"2026-01-01T00:00:00.000Z","lastRequest":"2026-01-23T00:00:00.000Z"},"metadata":{"idleRemindedAt":"2026-01-31T00:00:00.000Z"}}`, `{"updatedCount":1}`},
		{"updateKey", `{"key":{"id":"system","createdAt":"2026-01-01T00:00:00.000Z","lastRequest":null},"metadata":{"expiryRemindedFor":"2026-02-01T00:00:00.000Z"}}`, `{"updatedCount":1}`},
		{"disableIfIdle", `{"identityId":"identity","key":{"id":"system","createdAt":"2026-01-01T00:00:00.000Z","lastRequest":null},"days":14,"now":"2026-01-31T00:00:00.000Z"}`, `true`},
		{"remindSystemKey", `{"identityId":"another","remindedAt":"2026-01-31T00:00:00.000Z"}`, `{"updatedCount":1}`},
		{"deliverNotices", `{}`, `0`},
	}
	index := 0
	instance, err := program.(script.HostInstantiator).InstantiateWithHost(t.Context(), func(_ context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
		if index == len(calls) {
			t.Errorf("unexpected host call %s", method)
			return nil, errors.New("unexpected idle host call")
		}
		call := calls[index]
		index++
		var got, want map[string]any
		if json.Unmarshal(payload, &got) != nil || json.Unmarshal([]byte(call.payload), &want) != nil ||
			method != "apiKeys.idle."+call.method || !reflect.DeepEqual(got, want) {
			t.Errorf("host call = %s %s, want %s %s", method, payload, call.method, call.payload)
			return nil, errors.New("incorrect idle host call")
		}
		return json.RawMessage(call.result), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { instance.Close() })
	got, err := instance.Invoke(t.Context(), json.RawMessage(`null`))
	if err != nil {
		t.Fatal(err)
	}
	var summary map[string]int
	want := map[string]int{"reminded": 2, "disabled": 2, "expiring": 1, "notices": 0}
	if json.Unmarshal(got, &summary) != nil || !reflect.DeepEqual(summary, want) || index != len(calls) {
		t.Fatalf("sweep result = %s after %d of %d host calls", got, index, len(calls))
	}
}
