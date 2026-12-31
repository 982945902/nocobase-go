package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"time"

	"nocobase.local/server/internal/approvals"
	"nocobase.local/server/internal/moe"
)

func main() {
	source, err := os.ReadFile("../../plugins/app-plugin-approvals/shared/expressions.ts")
	if err != nil {
		log.Fatal(err)
	}
	condition, err := approvals.CompileCondition(moe.Compiler{}, string(source))
	if err != nil {
		log.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /approvals/condition", func(w http.ResponseWriter, r *http.Request) {
		input, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil || !json.Valid(input) {
			http.Error(w, "invalid JSON", 400)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 250*time.Millisecond)
		defer cancel()
		result, err := condition.Call(ctx, input)
		if err != nil {
			http.Error(w, "condition evaluation failed", 422)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(result)
	})
	server := http.Server{Addr: "127.0.0.1:43129", Handler: mux, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second}
	log.Fatal(server.ListenAndServe())
}
