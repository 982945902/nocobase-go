package main

import (
	"strings"
	"testing"

	"nocobase.local/server/internal/stockdb/snapshot"
)

func TestRequireFirstOfficialApply(t *testing.T) {
	for _, result := range []string{
		`{"ok":false,"command":"db apply","result":{"results":[{"kind":"migrations","connection":"main","executed":["create"]}]}}`,
		`{"ok":true,"command":"db seed","result":{"results":[{"kind":"migrations","connection":"main","executed":["create"]}]}}`,
		`{"ok":true,"command":"db apply","result":{"results":[{"kind":"migrations","connection":"main","executed":[]},{"kind":"migrations","connection":"analytics","executed":["create"]}]}}`,
	} {
		if _, err := migrationNames([]byte(result)); err == nil {
			t.Fatalf("accepted non-first db apply report %s", result)
		}
	}
}

func TestRejectDifferentLedgerOrder(t *testing.T) {
	const report = `{"ok":true,"command":"db apply","result":{"results":[{"kind":"migrations","connection":"main","executed":["first","second"]}]}}`
	expected, err := migrationNames([]byte(report))
	if err != nil {
		t.Fatal(err)
	}
	if err := matchMigrationReport([]snapshot.Migration{{Name: "second"}, {Name: "first"}}, expected); err == nil || !strings.Contains(err.Error(), "entry 1") {
		t.Fatalf("ledger mismatch = %v", err)
	}
	if err := matchMigrationReport([]snapshot.Migration{{Name: "first"}, {Name: "second"}}, expected); err != nil {
		t.Fatal(err)
	}
}
