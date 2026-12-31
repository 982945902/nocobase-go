package agentprotocol

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestOutputFilter(t *testing.T) {
	secret := "local-private-value"
	replace := strings.NewReplacer(secret, "[REDACTED]")
	for _, sample := range []string{secret, "fgr_" + strings.Repeat("q", 30), "ghp_" + strings.Repeat("a", 36), "AKIA" + strings.Repeat("9", 16), "Bearer 12345678901234567890", "password=local-only", "https://name:pass@example.test", "?token=local-secret", "-----BEGIN PRIVATE KEY-----\nlocal-data\n-----END PRIVATE KEY-----"} {
		for i := 1; i < len(sample); i++ {
			var f OutputFilter
			actual := f.Write("前。"+sample[:i], []string{secret}, replace) + f.Write(sample[i:]+" finished!", []string{secret}, replace)
			want := MaskOutput(replace.Replace("前。" + sample + " finished!"))
			if !strings.HasPrefix(want, actual) || !strings.HasPrefix(actual, "前。") {
				t.Fatalf("unsafe split %d of length %d", i, len(sample))
			}
		}
	}
	var f OutputFilter
	if f.Write("Bearer "+strings.Repeat("x", 2050), nil, nil) != "" || f.Write("hidden suffix!", nil, nil) != "" {
		t.Fatal("leaked after oversized credential")
	}
	if s, cut := LimitOutput(strings.Repeat("界", 22000)); !cut || len(s) != 65535 || !utf8.ValidString(s) {
		t.Fatal("split UTF-8 snapshot")
	}
	for _, n := range []int{0, 100, 101} {
		id := strings.Repeat("𠀀", n)
		if _, ok := ParseOutput("text", map[string]any{"phase": "end", "blockId": id}); ok != (n == 100) {
			t.Fatal("UTF-16 block ID", n)
		}
	}
	for _, raw := range []map[string]any{{"phase": "start", "blockId": "a"}, {"phase": "delta", "blockId": "a", "untrusted": true}} {
		if _, ok := ParseOutput("text", raw); ok {
			t.Fatal("invalid output metadata")
		}
	}
}
