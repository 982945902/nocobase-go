package application

import (
	"slices"
	"strings"
	"testing"

	"nocobase.local/server/internal/migration"
)

func TestPostgresProviderSampleData(t *testing.T) {
	for _, tc := range []struct {
		name, settings string
		automatic      bool
		explicit       bool
	}{
		{"explicit", `{}`, false, true},
		{"automatic", `{"app":{"sampleData":true}}`, true, false},
		{"auto-run disabled", `{"app":{"sampleData":true},"database":{"seeds":{"autoRun":false}}}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cfg, _ := stagePostgresPlugins(t, tc.settings, "app-plugin-lifecycle-example")
			app, err := Start(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := app.Close(); err != nil {
					t.Error(err)
				}
			})
			runner, err := migration.New(app.db, migration.Options{})
			if err != nil {
				t.Fatal(err)
			}
			wantNames := []string{"lifecycle-example/records", "lifecycle-example/invoices"}
			check := func(built bool) [3]int {
				t.Helper()
				var counts [3]int
				if err := app.db.QueryRowContext(ctx, `SELECT
					(SELECT COUNT(*) FROM lifecycle_example_tickets),
					(SELECT COUNT(*) FROM lifecycle_example_invoices WHERE order_ref IN ('1024', '1025', '1026')),
					(SELECT COUNT(*) FROM lifecycle_example_transitions)`).Scan(&counts[0], &counts[1], &counts[2]); err != nil {
					t.Fatal(err)
				}
				history, err := runner.SeedHistory(ctx)
				if err != nil {
					t.Fatal(err)
				}
				var sampleNames []string
				for _, record := range history {
					name, isSample := strings.CutPrefix(record.Name, "sample-data:")
					if !isSample {
						continue
					}
					if record.PackageName != "@nocobase/app-plugin-lifecycle-example" || record.Status != "executed" || record.DurationMs == nil {
						t.Fatalf("unexpected sample history record %+v", record)
					}
					sampleNames = append(sampleNames, name)
				}
				if built && (!slices.Equal(sampleNames, wantNames) || counts[0] == 0 || counts[1] != 3 || counts[2] <= counts[0]+counts[1]) {
					t.Fatalf("missing sample records or history: counts %v, history %v", counts, sampleNames)
				}
				if !built && (counts != [3]int{} || len(sampleNames) != 0) {
					t.Fatalf("unexpected sample records or history: counts %v, history %v", counts, sampleNames)
				}
				return counts
			}
			before := check(tc.automatic)
			if tc.explicit {
				result, err := app.RunSampleData(ctx)
				if err != nil || len(result.Failed) != 0 || !slices.Equal(result.Executed, wantNames) {
					t.Fatalf("building samples: %+v, %v", result, err)
				}
				before = check(true)
			}
			result, err := app.RunSampleData(ctx)
			if err != nil || len(result.Executed)+len(result.Failed)+len(result.Skipped) != 0 {
				t.Fatalf("repeating samples: %+v, %v", result, err)
			}
			if after := check(tc.automatic || tc.explicit); after != before {
				t.Fatalf("repeat changed sample records: %v to %v", before, after)
			}
		})
	}
}
