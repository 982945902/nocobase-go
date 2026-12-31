package online

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"

	"mvdan.cc/sh/v3/interp"
)

func (e *Execution) appCommand(ctx context.Context, v *virtualFS, args []string) error {
	streams := interp.HandlerCtx(ctx)
	help := func() {
		fmt.Fprintln(streams.Stdout, "conversation list [--query TEXT] [--agent ID] [--limit N]\nconversation get ID\nconversation update ID --file JSON_FILE")
	}
	fail := func(message string) error {
		fmt.Fprintln(streams.Stderr, message)
		return interp.Exit(1)
	}
	if len(args) == 0 || len(args) == 1 && (args[0] == "--help" || args[0] == "help") ||
		len(args) == 2 && args[0] == "conversation" && args[1] == "--help" ||
		len(args) == 3 && args[0] == "docs" && args[1] == "conversation" {
		help()
		return nil
	}
	if args[0] != "conversation" || len(args) < 2 {
		return fail("Unknown application command. Use --help.")
	}
	command := args[1]
	args = args[2:]
	if len(args) == 1 && args[0] == "--help" {
		help()
		return nil
	}
	method, endpoint := http.MethodGet, "/api/agents/conversations"
	var body []byte
	jsonOutput := false
	switch command {
	case "list":
		query := make(url.Values)
		flags := map[string]string{"--query": "q", "--agent": "agentId", "--limit": "pageSize", "--archived": "archived", "--page-token": "pageToken", "--mode": "mode", "--source": "source"}
		for len(args) != 0 {
			flag := args[0]
			args = args[1:]
			if flag == "--json" {
				jsonOutput = true
				continue
			}
			key, found := flags[flag]
			if !found || len(args) == 0 {
				return fail("Invalid conversation list argument.")
			}
			query.Set(key, args[0])
			args = args[1:]
		}
		if len(query) > 0 {
			endpoint += "?" + query.Encode()
		}
	case "get", "update":
		if len(args) == 0 {
			return fail("Specify a conversation ID.")
		}
		if args[0] == "--conversation" {
			args = args[1:]
		}
		if len(args) == 0 || !toolName.MatchString(args[0]) {
			return fail("Specify a valid conversation ID.")
		}
		endpoint += "/" + args[0]
		args = args[1:]
		if command == "update" {
			method = http.MethodPatch
			if len(args) < 2 || args[0] != "--file" {
				return fail("Specify a virtual JSON file with --file.")
			}
			var err error
			body, err = appCommandBody(ctx, v, args[1])
			if err != nil {
				return fail("Invalid conversation update JSON file.")
			}
			args = args[2:]
		}
		if len(args) > 0 && (len(args) != 1 || args[0] != "--json") {
			return fail("Invalid conversation command argument.")
		}
	default:
		return fail("Unknown application command. Use --help.")
	}
	data, status, err := Dispatch(ctx, e.service.handler, method, endpoint, body)
	if err != nil {
		return fail("The application command could not complete.")
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		message := strings.TrimSpace(string(data))
		if message == "" {
			message = http.StatusText(status)
		}
		return fail(message)
	}
	if len(data) != 0 {
		if command == "list" && !jsonOutput {
			return conversationTable(streams.Stdout, data)
		}
		_, err = fmt.Fprintln(streams.Stdout, strings.TrimSpace(string(data)))
	}
	return err
}

func conversationTable(out io.Writer, data []byte) error {
	var result struct {
		Data []struct {
			ID, Title, LastMessageAt string
			Agent                    struct{ Name string }
			Read                     bool
		}
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return err
	}
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "ID\tTITLE\tAGENT\tLAST MESSAGE\tREAD")
	clean := strings.NewReplacer("\r", " ", "\n", " ", "\t", " ")
	for _, item := range result.Data {
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%t\n", clean.Replace(item.ID), clean.Replace(item.Title), clean.Replace(item.Agent.Name), clean.Replace(item.LastMessageAt), item.Read)
	}
	return table.Flush()
}

func appCommandBody(ctx context.Context, v *virtualFS, name string) ([]byte, error) {
	file, err := v.open(ctx, name, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, maxToolJSON+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxToolJSON || !json.Valid(body) {
		return nil, fs.ErrInvalid
	}
	return body, nil
}
