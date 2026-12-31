package tsroutes

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"nocobase.local/server/internal/mail"
)

//go:embed mail_core.js
var mailCoreModule string

//go:embed mail_metadata.js
var mailMetadataModule string

func validateMailRoutes(spec manifest, o Options) error {
	if !o.InspectSubscriptions && (o.MailCore == nil || o.Authorization == nil || !o.Authorization.Mail || o.Authorization.Service == nil || o.Authorization.Permissions == nil) {
		return errors.New("mail host required")
	}
	seen := make(map[string]bool, len(spec.Routes))
	for _, e := range spec.Routes {
		key := e.Method + " " + e.Path
		if !mail.ScriptRoute(e.Method, e.Path) || seen[key] || e.Scope != "api" || !e.Auth || !e.Authz || e.ScopedKeys != strings.HasPrefix(e.Path, "/mail/") || e.StandaloneAuth || e.Repository != nil {
			return fmt.Errorf("invalid mail route %s", key)
		}
		seen[key] = true
	}
	if len(seen) != mail.ScriptRouteCount() {
		return errors.New("incomplete mail routes")
	}
	return nil
}

type mailKey struct{}

func (s *serviceRuntime) pruneMailFolders(ctx context.Context, prune *mail.FolderPrune) error {
	g, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := g.requestContext(ctx)
	defer cancel()
	ctx = context.WithValue(ctx, mailKey{}, &mailRequest{prune: prune})
	payload, err := json.Marshal(map[string]any{"mailPrune": prune})
	if err != nil {
		return err
	}
	out, err := g.Invoke(ctx, payload)
	if err != nil {
		return err
	}
	_, err = serviceResult(out)
	return err
}
func (s *serviceRuntime) removeMailBatch(ctx context.Context, batch *mail.Removal) (bool, error) {
	g, err := s.acquire(ctx)
	if err != nil { return false, err }
	ctx, cancel := g.requestContext(ctx)
	defer cancel()
	req := &mailRequest{removal: batch}
	ctx = context.WithValue(ctx, mailKey{}, req)
	out, err := req.execute(ctx, g.Invoke, json.RawMessage(`{"mailRemoval":true}`))
	if err != nil { return false, err }
	value, err := serviceResult(out)
	if err != nil { return false, err }
	var more bool
	err = json.Unmarshal(value, &more)
	return more, err
}

func (s *serviceRuntime) mailCallback(ctx context.Context, meta *mail.Metadata, input map[string]any) (json.RawMessage, error) {
	g, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	ctx, cancel := g.requestContext(ctx)
	defer cancel()
	req := &mailRequest{meta: meta}
	ctx = context.WithValue(ctx, mailKey{}, req)
	payload, err := json.Marshal(map[string]any{"mailCallback": input})
	if err != nil {
		return nil, err
	}
	out, err := req.execute(ctx, g.Invoke, payload)
	if err != nil {
		return nil, err
	}
	return serviceResult(out)
}

func (s *serviceRuntime) mailWebhook(ctx context.Context, hook *mail.Webhook, input map[string]any) (json.RawMessage, error) {
	g, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	ctx, cancel := g.requestContext(ctx)
	defer cancel()
	ctx = context.WithValue(ctx, mailKey{}, &mailRequest{webhook: hook})
	payload, err := json.Marshal(map[string]any{"mailWebhook": input})
	if err != nil {
		return nil, err
	}
	out, err := g.Invoke(ctx, payload)
	if err != nil {
		return nil, err
	}
	return serviceResult(out)
}

type mailRequest struct {
	meta      *mail.Metadata
	webhook   *mail.Webhook
	prune     *mail.FolderPrune
	removal   *mail.Removal
	providers bool
	pending string
}

func (s *serviceRuntime) mailHost(ctx context.Context, method string, raw json.RawMessage) (json.RawMessage, error) {
	b := s.options.MailCore
	if phase, _ := ctx.Value(startupPhaseKey{}).(*startupPhase); phase != nil && phase.command == "start" && method == "mailCore.start" {
		if err := b.Start(s.lifetime, s.pruneMailFolders, s.removeMailBatch, s.mailWebhook, s.mailCallback); err != nil {
			return nil, err
		}
		return json.Marshal(b.ProviderDefinitions())
	}
	req, _ := ctx.Value(mailKey{}).(*mailRequest)
	if req == nil {
		return nil, errors.New("mail call outside a request")
	}
	var result any
	var err error
	switch {
	case req.webhook != nil:
		if method == "mailCore.meta.messages" {
			method = "mailCore.push.query"
		}
		op, ok := strings.CutPrefix(method, "mailCore.push.")
		if !ok {
			return nil, errors.New("unsupported mail webhook call")
		}
		result, err = req.webhook.Call(ctx, op, raw)
	case req.removal != nil:
		if method == "mailCore.removal.cleanup" && req.pending == "" {
			req.pending = uuid.NewString()
			result = req.pending
		} else if op, ok := strings.CutPrefix(method, "mailCore.removal."); ok {
			result, err = req.removal.Call(ctx, op, raw)
		} else {
			return nil, errors.New("unsupported mail removal operation")
		}
	case req.prune != nil:
		result, err = req.prune.Call(ctx, method, raw)
	case method == "mailCore.discardUpload" && req.meta != nil && !req.providers:
		if _, err = req.meta.Call(ctx, "discardUpload", raw); err == nil {
			req.pending = uuid.NewString()
			result = req.pending
		}
	case method == "mailCore.provider" && !req.providers:
		if _, err = req.meta.Call(ctx, "provider", raw); err == nil {
			req.pending = uuid.NewString()
			result = req.pending
		}
	case method == "mailCore.providers" && req.providers:
		result, err = b.Providers(ctx)
	case strings.HasPrefix(method, "mailCore.meta.") && !req.providers:
		result, err = req.meta.Call(ctx, strings.TrimPrefix(method, "mailCore.meta."), raw)
	case method == "mailCore.random":
		var in struct{ Size int }
		if json.Unmarshal(raw, &in) != nil || in.Size < 1 || in.Size > 64 {
			return nil, errors.New("invalid mail randomness request")
		}
		data := make([]byte, in.Size)
		rand.Read(data)
		result = base64.RawURLEncoding.EncodeToString(data)
	default:
		return nil, errors.New("unsupported mail call")
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

func (req *mailRequest) execute(ctx context.Context, invoke invokeScript, payload json.RawMessage) (json.RawMessage, error) {
	for {
		out, err := invoke(ctx, payload)
		if req.pending == "" { return out, err }
		id := req.pending
		req.pending = ""
		var result any
		if err == nil {
			if req.removal != nil {
				result = req.removal.Cleanup(ctx)
			} else {
				result, err = req.meta.RunMessageOperation(ctx)
			}
		}
		if err == nil { err = ctx.Err() }
		if err != nil {
			clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			defer cancel()
			discard, _ := json.Marshal(map[string]any{"mailResume": map[string]any{"id":id,"discard":true}})
			_, _ = invoke(clean, discard)
			return nil, err
		}
		payload, err = json.Marshal(map[string]any{"mailResume": map[string]any{"id":id,"result":result}})
		if err != nil { return nil,err }
	}
}
