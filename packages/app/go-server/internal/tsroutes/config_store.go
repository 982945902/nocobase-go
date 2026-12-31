package tsroutes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"nocobase.local/server/internal/appearance"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/script"
	"nocobase.local/server/internal/tsquery"
	"os"
	"strconv"
)

const appearancePath = "/config/appearance"
const brandingPath = appearancePath + "/assets"

func validateConfigRoutes(spec manifest, options Options) error {
	if !options.InspectSubscriptions && (options.Appearance == nil || options.Authorization == nil || options.Authorization.Permissions == nil || !options.Authorization.Appearance) {
		return errors.New("configuration requires a trusted appearance binding")
	}
	required := map[string]bool{"GET " + appearancePath: true, "PATCH " + appearancePath: true, "POST " + brandingPath: true, "GET " + brandingPath + "/:file": false}
	for _, d := range spec.Routes {
		key := d.Method + " " + d.Path
		auth, ok := required[key]
		if !ok || d.Scope != "api" || d.Auth != auth || d.Authz != auth || d.StandaloneAuth {
			return errors.New("invalid configuration route")
		}
		delete(required, key)
	}
	if len(required) != 0 {
		return errors.New("missing configuration route")
	}
	return nil
}

func ConfigGrants() tsquery.Grants {
	columns := []string{"nodeId", "storeRevision", "deploymentRevision", "envRevision", "pendingRestart", "pendingRestartAll", "shadowed", "errors", "reconciledAt", "heartbeatAt", "startedAt"}
	return tsquery.Grants{"configMeta": {Select: []string{"id", "revision"}}, "configNodes": {Select: columns, Insert: columns, Update: columns[:len(columns)-1], Delete: []string{"nodeId", "heartbeatAt"}}}
}

type appearanceKey struct{}
type appearanceCall struct {
	route            declaration
	binding          *appearance.Binding
	actor, file      string
	upload, download []byte
	saved            bool
}

func (c *appearanceCall) exchange(key string, data []byte) ([]byte, error) {
	switch {
	case c.route.Path == brandingPath && key == "request" && data == nil && c.upload != nil:
		body := c.upload
		c.upload = nil
		return body, nil
	case c.route.Path == brandingPath && data != nil && !c.saved:
		c.saved = true
		return nil, c.binding.Put(key, data)
	case c.route.Path == brandingPath+"/:file" && data == nil && key == "appearance/"+c.file && c.download == nil:
		body, err := c.binding.Read(c.file)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		c.download = body
		return body, err
	}
	return nil, errors.New("invalid appearance asset operation")
}
func (c *appearanceCall) bind(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, appearanceKey{}, c)
	if c.route.Path != appearancePath {
		ctx = context.WithValue(ctx, script.BinaryKey{}, script.BinaryExchange(c.exchange))
	}
	return ctx
}
func (s *serviceRuntime) appearance(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
	c, _ := ctx.Value(appearanceKey{}).(*appearanceCall)
	var result any
	var err error
	switch {
	case method == "config.snapshot" && (c == nil || c.route.Path == appearancePath):
		result, err = s.options.Appearance.Snapshot(ctx)
	case method == "config.update" && c != nil && c.route.Method == http.MethodPatch && c.route.Path == appearancePath:
		result, err = c.binding.Update(ctx, c.actor, payload)
	default:
		return nil, errors.New("invalid configuration operation")
	}
	if err != nil {
		return nil, errors.New("configuration store unavailable")
	}
	return json.Marshal(result)
}
func (c *appearanceCall) writeAsset(w http.ResponseWriter, r *http.Request, reply response) error {
	if c.download == nil || reply.Status != 200 || reply.Body != nil || reply.Binary != nil || reply.Attachment != "appearance" {
		return errors.New("invalid appearance asset response")
	}
	size := strconv.Itoa(len(c.download))
	if values := reply.Headers["content-length"]; len(values) != 1 || values[0] != size {
		return errors.New("invalid appearance asset length")
	}
	delete(reply.Headers, "content-length")
	w.Header().Set("Content-Length", size)
	reply.Binary = c.download
	return reply.write(w, r)
}
func (c *appearanceCall) authorize(ctx context.Context, p *authorization.Permissions) error {
	action := "read"
	if c.route.Method != http.MethodGet {
		action = "manage"
	}
	c.actor = p.Principal().ID
	return p.Require(ctx, authorization.ActionAccess("config.appearance", action))
}
