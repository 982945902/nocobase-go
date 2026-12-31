package submission

import (
	"encoding/json"
	"testing"
)

func TestDigestMatchesTypeScript(t *testing.T) {
	// Expected SHA-256 values come from the original mutationDigest in Node.
	for _, tc := range []struct {
		name  string
		input any
		want  string
	}{
		{
			"numeric keys and JavaScript numbers",
			json.RawMessage(`{"b":{"10":1.2300,"2":-0,"01":1e-07,"4294967295":1e20,"4294967294":1e+21},"tag":"<>&\u2028\u2029","\ue000":1,"𐀀":2,"a":[9007199254740993,1e309,1e-999]}`),
			"0e81b11f9103d7afa729124a0ecb6d1f89c60803fa37ffcbd28b30ca8ac4ae05",
		},
		{
			"UTF-16 ordering and JSON escapes",
			json.RawMessage(`{"\udfff":1,"\\u2028":4,"\ud800":2,"\ud800\udc00":3,"a":0,"\u0061":5,"text":"\u0000\r\n\t\f\b\u000b\u007f\/\\\""}`),
			"3c8cbf6ae765b5d8d54f35b3d4058a73aef9b4afc80283a5bbaf3a4482f505d3",
		},
		{
			"struct fields and array order",
			struct {
				Z []int `json:"z"`
				A int   `json:"a"`
				B int   `json:"b,omitempty"`
			}{Z: []int{1, 2}, A: 3},
			"ac57d3b9ad7e2882642c27009fd9a0ba97a0c150bfea0d39df85da6e3be046ad",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Digest(tc.input)
			if err != nil || got != tc.want {
				t.Fatalf("Digest = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
