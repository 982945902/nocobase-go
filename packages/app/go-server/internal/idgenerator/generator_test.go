package idgenerator

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"nocobase.local/server/internal/config"
)

func TestTypeScriptReference(t *testing.T) {
	type result struct {
		Number *int64
		String *string
		Parts  *Parts
		Error  string
	}
	var scenarios []struct {
		Name    string
		Options map[string]any
		Steps   []struct {
			Op     string
			Value  any
			Repeat int
		}
		Error   string
		Results []result
	}
	fixture, err := os.ReadFile("testdata/reference.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(fixture, &scenarios); err != nil {
		t.Fatal(err)
	}

	for _, scenario := range scenarios {
		t.Run(scenario.Name, func(t *testing.T) {
			now := float64(epochSeconds * 1_000)
			generator, err := newGenerator(scenario.Options["workerId"], scenario.Options["epoch"], func() float64 { return now })
			if err != nil {
				if err.Error() != scenario.Error {
					t.Fatalf("constructor: got %q, want %q", err, scenario.Error)
				}
				return
			}
			if scenario.Error != "" {
				t.Fatalf("constructor: expected %q", scenario.Error)
			}

			index := 0
			for _, step := range scenario.Steps {
				var got result
				var err error
				switch step.Op {
				case "clock":
					switch value := step.Value.(type) {
					case float64:
						now = value
					case string:
						now, err = strconv.ParseFloat(value, 64)
						if err != nil {
							t.Fatal(err)
						}
					default:
						t.Fatalf("unknown clock fixture %v", value)
					}
					continue
				case "number":
					var id int64
					for range step.Repeat {
						id, err = generator.Generate()
						if err != nil {
							break
						}
					}
					got.Number = &id
				case "string":
					var id string
					id, err = generator.GenerateString()
					got.String = &id
				case "parse":
					var parts Parts
					parts, err = generator.Parse(step.Value)
					got.Parts = &parts
				default:
					t.Fatalf("unknown fixture operation %q", step.Op)
				}
				if err != nil {
					got = result{Error: err.Error()}
				}
				want := scenario.Results[index]
				if !reflect.DeepEqual(got, want) {
					gotJSON, _ := json.Marshal(got)
					wantJSON, _ := json.Marshal(want)
					t.Errorf("operation %d (%s): got %s, want %s", index, step.Op, gotJSON, wantJSON)
				}
				index++
			}
			if index != len(scenario.Results) {
				t.Fatalf("ran %d operations, fixture has %d results", index, len(scenario.Results))
			}
		})
	}
}

func TestConcurrentGenerationSharesOneSequence(t *testing.T) {
	const calls = 256
	generator, err := newGenerator(3, 0, func() float64 { return 1_000 })
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		id  int64
		err error
	}
	results := make(chan outcome, calls)
	start := make(chan struct{})
	for index := range calls {
		go func() {
			<-start
			if index%2 == 0 {
				id, err := generator.Generate()
				results <- outcome{id, err}
				return
			}
			text, err := generator.GenerateString()
			if err != nil {
				results <- outcome{err: err}
				return
			}
			id, err := strconv.ParseInt(text, 10, 64)
			results <- outcome{id, err}
		}()
	}
	close(start)

	seen := [calls]bool{}
	for range calls {
		result := <-results
		if result.err != nil {
			t.Fatal(result.err)
		}
		sequence := result.id - (2_097_152 + 3*65_536)
		if sequence < 0 || sequence >= calls || seen[sequence] {
			t.Fatalf("unexpected or duplicate sequence %d", sequence)
		}
		seen[sequence] = true
	}
}

func TestDeploymentRestartWithinSecond(t *testing.T) {
	cfg := config.Config{Paths: config.Paths{Storage: t.TempDir()}}
	now := float64(epochSeconds+100) * 1000
	open := func() *Generator {
		t.Helper()
		g, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		g.clock = func() float64 { return now }
		return g
	}
	old := open()
	first, err := old.Generate()
	if err != nil || first != 100*idsPerSecond {
		t.Fatalf("first ID: %d %v", first, err)
	}
	type result struct {
		id  int64
		err error
	}
	const count = 130
	values := make(chan result, 2*count)
	for _, g := range []*Generator{old, open()} {
		go func() {
			for range count {
				id, err := g.Generate()
				values <- result{id, err}
			}
		}()
	}
	seen := map[int64]bool{first: true}
	for range 2 * count {
		v := <-values
		if v.err != nil || seen[v.id] || v.id < first || v.id > first+maxSequence {
			t.Fatalf("overlapping or invalid worker sequence %d: %v", v.id, v.err)
		}
		seen[v.id] = true
	}
	next := open()
	id, err := next.Generate()
	if err != nil || seen[id] {
		t.Fatalf("restart reused ID %d: %v", id, err)
	}
	now += float64(1<<32) * 1000
	if _, err := old.Generate(); err != errUnsafeID {
		t.Fatalf("out-of-range timestamp: %v", err)
	}
	now = float64(epochSeconds+100) * 1000
	if id, err = old.Generate(); err != nil || seen[id] {
		t.Fatalf("invalid timestamp rewound an issued sequence: %d %v", id, err)
	}
	now += 1000
	if id, err = old.Generate(); err != nil || id != first+idsPerSecond {
		t.Fatalf("new second did not start a fresh sequence: %d %v", id, err)
	}
	now -= 1000
	if _, err := open().Generate(); err == nil {
		t.Fatal("restarted clock behind the persisted watermark issued an ID")
	}
}

func TestNewUsesDeploymentSettings(t *testing.T) {
	for _, test := range []struct {
		name string
		yaml string
		env  map[string]string
		want int64
		err  string
	}{
		{name: "defaults"},
		{name: "unrelated settings", yaml: "app: { name: sample }\n"},
		{name: "YAML worker and millisecond epoch", yaml: "snowflake: { workerId: 7, epoch: 1605024000000 }\n", want: 458_752},
		{name: "environment overrides worker", yaml: "snowflake: { workerId: 7 }\n", env: map[string]string{"SNOWFLAKE_WORKER_ID": "31"}, want: 2_031_616},
		{name: "malformed worker", yaml: "snowflake: { workerId: '7' }\n", err: errWorkerInteger.Error()},
		{name: "null section", yaml: "snowflake: null\n", err: errWorkerInteger.Error()},
		{name: "invalid epoch", yaml: "snowflake: { epoch: -1 }\n", err: errInvalidEpoch.Error()},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			if test.yaml != "" {
				if err := os.WriteFile(filepath.Join(root, "config.yml"), []byte(test.yaml), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{}, Env: test.env})
			if err != nil {
				t.Fatal(err)
			}
			generator, err := New(cfg)
			if test.err != "" {
				if err == nil || err.Error() != test.err {
					t.Fatalf("got %v, want %q", err, test.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			generator.clock = func() float64 { return 1_605_024_000_000 }
			id, err := generator.Generate()
			if err != nil || id != test.want {
				t.Fatalf("ID = %d, %v, want %d", id, err, test.want)
			}
		})
	}
}
