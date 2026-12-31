package mail

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
)

type Webhook struct {
	service              *service
	typ, name            string
	proof                bool
	matched, subscribers map[string]bool
}
type WebhookHandler func(context.Context, *Webhook, map[string]any) (json.RawMessage, error)

func (b *Binding) handleWebhook(w http.ResponseWriter, r *http.Request) error {
	reject := func(status int) error { return respond(w, status, obj{"accepted": false}) }
	const limit = 1000000
	if r.ContentLength > limit {
		return reject(413)
	}
	svc := b.service
	cfg, err := svc.runtimeSettings(r.Context())
	if err != nil {
		return err
	}
	p := &Webhook{service: svc, typ: r.PathValue("providerType"), name: r.PathValue("providerName"), matched: map[string]bool{}, subscribers: map[string]bool{}}
	secret := text(cfg["pushWebhookSecret"]["value"])
	incoming := r.PathValue("secret")
	audience := strings.TrimSpace(text(svc.Config.Setting("mail.gmailPushAudience").Value))
	signer := strings.TrimSpace(text(cfg["gmailPushServiceAccount"]["value"]))
	oidc := p.typ == "gmail" && audience != "" && signer != ""
	if secret == "" || text(cfg["pushWebhookUrl"]["value"]) == "" || cfg["pushEnabled"]["value"] == false || incoming == "" && !oidc || incoming != "" && !secretMatches(incoming, secret) {
		return reject(401)
	}
	if oidc {
		p.proof = verifyGooglePush(r.Context(), r.Header.Get("Authorization"), audience, signer)
		if !p.proof {
			return reject(401)
		}
	}

	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return reject(400)
	}
	if len(raw) > limit {
		return reject(413)
	}
	marker := newID()
	path := "/mail/webhooks/" + url.PathEscape(p.typ) + "/" + url.PathEscape(p.name)
	if incoming != "" {
		path += "/" + marker
	}
	challenge := r.URL.Query().Get("validationToken")
	if r.URL.Query().Has("validationToken") {
		path += "?validationToken=" + marker
	}
	providers := obj{}
	if _, err := svc.provider(r.Context(), p.typ, p.name); err == nil {
		providers[p.name] = obj{"type": p.typ}
	}
	settings := obj{"pushWebhookSecret": marker, "pushWebhookUrl": "/mail/webhooks", "providers": providers}
	if oidc {
		settings["gmailPushAudience"] = audience
		settings["gmailPushServiceAccount"] = signer
	}
	body := ""

	if len(raw) > 0 && strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		var data obj
		if !json.Valid(raw) {
			body = "!"
		} else {
			_ = json.Unmarshal(raw, &data)
			safe := obj{}
			switch p.typ {
			case "gmail":
				if value, ok := object(data["message"])["data"].(string); ok {
					safe["message"] = obj{"data": value}
				}
			case "microsoft":
				if items, ok := data["value"].([]any); ok {
					list := make([]obj, 0, min(len(items), 101))
					for _, v := range items {
						item := object(v)
						id, idOK := item["subscriptionId"].(string)
						state, stateOK := item["clientState"].(string)
						if !idOK || !stateOK {
							list = []obj{{}}
							break
						}
						if len(list) == 101 {
							continue
						}
						proof := "invalid"
						if secretMatches(state, secret) {
							proof = marker
						}
						list = append(list, obj{"subscriptionId": id, "clientState": proof})
					}
					safe["value"] = list
				}
			}
			body = encode(safe)
		}
	}

	b.mu.Lock()
	invoke := b.webhook
	b.mu.Unlock()
	if invoke == nil {
		return errMetadataScope
	}
	reply, err := invoke(r.Context(), p, obj{"path": path, "body": body, "settings": settings})
	if err != nil {
		return err
	}
	var answer struct {
		Status int
		Body   string
	}
	if json.Unmarshal(reply, &answer) != nil {
		return errMetadataScope
	}
	switch answer.Status {
	case 200:
		if p.typ != "microsoft" || answer.Body != marker || !r.URL.Query().Has("validationToken") {
			return errMetadataScope
		}
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(200)
		_, err = io.WriteString(w, challenge)
		return err
	case 202, 400, 401, 404, 413:
		var ack struct{ Accepted *bool }
		if json.Unmarshal([]byte(answer.Body), &ack) != nil || ack.Accepted == nil || *ack.Accepted != (answer.Status == 202) {
			return errMetadataScope
		}
		return respond(w, answer.Status, obj{"accepted": *ack.Accepted})
	}
	return errMetadataScope
}

func (p *Webhook) Call(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	if method == "verified" {
		return p.proof, nil
	}
	if method == "schedule" {
		var batch struct{ IDs []string }
		if json.Unmarshal(raw, &batch) != nil || len(batch.IDs) != len(p.matched) {
			return nil, errMetadataScope
		}
		if len(batch.IDs) == 0 {
			return true, nil
		}
		err := p.service.atomic(ctx, func(tx sqlWriter) error {
			for _, id := range batch.IDs {
				if !p.matched[id] {
					return errMetadataScope
				}
				delete(p.matched, id)
				if err := p.service.persistPushSync(ctx, tx, id); err != nil {
					return err
				}
			}
			return nil
		})
		return true, err
	}
	var q messageSelect
	if method != "query" || json.Unmarshal(raw, &q) != nil || len(q.Filters) < 3 || q.Filters[0].Column != "providerType" || q.Filters[0].Value != p.typ || q.Filters[1].Column != "providerName" || q.Filters[1].Value != p.name {
		return nil, errMetadataScope
	}
	var values []any
	var statement string
	switch q.Table {
	case "mailPushSubscriptions":
		if p.typ != "microsoft" || len(q.Filters) != 3 || q.Filters[2].Column != "providerSubscriptionId" {
			return nil, errMetadataScope
		}
		values, _ = q.Filters[2].Value.([]any)
		statement = "SELECT account_id AS \"accountId\" FROM mail_push_subscriptions WHERE provider_type=? AND provider_name=? AND provider_subscription_id IN ("

	case metaAccounts:
		if len(q.Filters) != 4 || q.Filters[2].Column != "status" || q.Filters[2].Value != "active" || q.Filters[3].Op != "or" || len(q.Filters[3].Terms) != 1 {
			return nil, errMetadataScope
		}
		filter := q.Filters[3].Terms[0]
		values, _ = filter.Value.([]any)
		column := "address"
		if p.typ == "microsoft" {
			column = "id"
			for _, id := range values {
				if !p.subscribers[text(id)] {
					return nil, errMetadataScope
				}
			}
		}
		if filter.Column != column || filter.Op != "in" {
			return nil, errMetadataScope
		}
		statement = "SELECT id,provider_type AS \"providerType\",provider_name AS \"providerName\",status,scopes FROM mail_accounts WHERE provider_type=? AND provider_name=? AND status='active' AND " + column + " IN ("
	default:
		return nil, errMetadataScope
	}

	if len(values) == 0 || len(values) > 100 {
		return nil, errMetadataScope
	}
	for _, v := range values {
		if _, ok := v.(string); !ok {
			return nil, errMetadataScope
		}
	}
	args := append([]any{p.typ, p.name}, values...)
	rows, e := readRows(ctx, p.service.sql, statement+placeholders(len(values))+")", args...)
	if e != nil {
		return nil, e
	}
	for _, row := range rows {
		if q.Table == metaAccounts {
			p.matched[text(row["id"])] = true
		} else {
			p.subscribers[text(row["accountId"])] = true
		}
	}
	return rows, nil
}
