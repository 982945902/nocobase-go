package models

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestEmbeddingResponseOrdersVectorsAndAccountsForTokens(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		valid      bool
	}{
		{"reordered", `{"data":[{"index":1,"embedding":[2,3]},{"index":0,"embedding":[1,2]}],"usage":{"prompt_tokens":7}}`, true},
		{"duplicate index", `{"data":[{"index":0,"embedding":[2,3]},{"index":0,"embedding":[1,2]}]}`, false},
		{"wrong dimension", `{"data":[{"index":0,"embedding":[2,3]},{"index":1,"embedding":[1,2,3]}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.Path != "/embeddings" || r.Header.Get("Authorization") != "Bearer fixture-token" {
					t.Errorf("unexpected embedding request: %s %s", r.Method, r.URL.Path)
				}
				var input struct {
					Model      string   `json:"model"`
					Input      []string `json:"input"`
					Dimensions int      `json:"dimensions"`
				}
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.Model != "fixture" || input.Dimensions != 2 || !reflect.DeepEqual(input.Input, []string{"first", "second"}) {
					t.Errorf("embedding request = %+v, %v", input, err)
				}
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			provider := connection{provider: providerOf("openai-compatible"), baseURL: srv.URL, key: "fixture-token", demoClient: srv.Client()}
			var tokens int64
			result, err := provider.embed(t.Context(), "fixture", new(2), []string{"first", "second"}, false, &tokens)
			if !tc.valid {
				if err == nil {
					t.Fatal("invalid vectors were accepted")
				}
				return
			}
			if err != nil || tokens != 7 || !reflect.DeepEqual(result, [][]float32{{1, 2}, {2, 3}}) {
				t.Fatalf("embedding result = %+v, tokens = %d, error = %v", result, tokens, err)
			}
		})
	}
}
