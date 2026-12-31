package tsroutes

import (
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"

	"nocobase.local/server/internal/audit"
)

const approvalSettingsPath = "/approvalFlows/:key/settings"

type approvalSettingsKey struct{}

type approvalRemovalKey struct{}

const approvalFlowPath = "/approvalFlows/:key"
const approvalVersionPath = "/approvalFlows/:key/versions/:versionNo"

func approvalAudit(path string, next http.Handler) http.Handler {
	operation, title, collection := "settings", "Change an approval flow’s settings", "approvalFlows"
	switch path {
	case approvalFlowPath:
		operation, title = "deleteFlow", "Delete an approval flow"
	case approvalVersionPath:
		operation, title, collection = "deleteVersion", "Delete an approval version", "approvalFlowVersions"
	}
	capture := false
	return audit.DescribeAudit(audit.RouteOptions{
		Resource: "approvalFlows", Action: "approvalFlows." + operation, OperationName: title,
		OperationNameI18n: &audit.Translation{Namespace: ApprovalsPlugin, Key: "audit.operations." + operation}, CaptureBody: &capture,
		Target: func(r *http.Request) audit.Targets {
			key := r.PathValue("key")
			if path == approvalVersionPath {
				key += "/v" + r.PathValue("versionNo")
			}
			return audit.Targets{Targets: []audit.Target{{Collection: collection, Key: key}}}
		},
	}, next.ServeHTTP)
}

func approvalSettingsBody(r *http.Request, input *requestInput) error {
	const max = 256 * 1024
	if r.Body == nil {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, max+1))
	if err != nil {
		return err
	}
	input.ByteLength = len(raw)
	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if !strings.HasPrefix(kind, "application/") || kind != "application/json" && !strings.HasSuffix(kind, "+json") {
		return nil
	}
	input.Headers["content-type"] = "application/json"
	if len(raw) > max {
		return nil
	}
	var value any
	if json.Unmarshal(raw, &value) != nil {
		input.Body = "{"
		return nil
	}
	if fields, ok := value.(map[string]any); ok {
		for name, v := range fields {
			switch x := v.(type) {
			case string:
				if name != "currentVersionId" {
					fields[name] = ""
				} else if x != "" && x != "null" && (len(x) > 19 || strings.Trim(x, "0123456789") != "") {
					fields[name] = "invalid"
				}
			case map[string]any:
				fields[name] = map[string]any{}
			case []any:
				fields[name] = []any{}
			}
		}
	} else {
		switch value.(type) {
		case []any:
			value = []any{}
		case string:
			value = ""
		}
	}
	projected, err := json.Marshal(value)
	if err != nil {
		return err
	}
	input.Body = string(projected)
	return nil
}
