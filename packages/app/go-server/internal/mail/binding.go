package mail

import (
	"context"
	"errors"
	"net/http"

	"sync"

	"nocobase.local/server/internal/agents/host"
)

const PackageName = "@nocobase/app-plugin-mail"

func ScriptRoute(method, path string) bool {
	_, ok := metadataScopes[method+" "+path]
	return ok || method == "GET" && path == "/me/mail/providers"
}
func ScriptRouteCount() int { return len(metadataScopes) + 1 }

type Binding struct {
	service *service
	mu      sync.Mutex
	start   func(context.Context) (func(), error)
	stop    func()
	webhook WebhookHandler
	callback CallbackHandler
}

func NewBinding(ctx context.Context, h *host.Host) (*Binding, error) {
	s, err := newService(h)
	if err != nil {
		return nil, err
	}
	s.wakeOutbox = make(chan struct{}, 1)
	start, err := s.prepareIMAPIdle(ctx)
	if err != nil {
		return nil, err
	}
	return &Binding{service: s, start: start}, nil
}
func (b *Binding) RegisterCallbacks(mux *http.ServeMux) error {
	b.service.registerCallbacks(mux, b.handleCallback, b.handleWebhook)
	return nil
}
func (b *Binding) Start(ctx context.Context, prune func(context.Context, *FolderPrune) error, remove func(context.Context, *Removal) (bool, error), webhook WebhookHandler, callback CallbackHandler) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stop != nil {
		return nil
	}
	if b.start == nil {
		return errors.New("mail runtime closed")
	}
	b.service.pruneFolders = prune
	b.service.removeBatch = remove
	b.webhook = webhook
	b.callback = callback
	b.service.wakeRemoval = make(chan struct{}, 1)
	stop, err := b.start(ctx)
	if err != nil {
		return err
	}
	b.start, b.stop = nil, stop
	return nil
}
func (b *Binding) Close() {
	b.mu.Lock()
	stop := b.stop
	b.start, b.stop = nil, nil
	b.webhook = nil
	b.callback = nil
	b.mu.Unlock()
	if stop != nil {
		stop()
	}
}
func (b *Binding) Open(actor, method, path string, r *http.Request) *Metadata {
	m := NewMetadata(b.service.DB, actor, method, path, r.PathValue("accountId"))
	if m.scope.authorize {
		m.authorization = &authorizationAttempt{request: r}
	}
	if m.scope.connect {
		m.connection = &connectionAttempt{}
	}
	m.messageID, m.conversationID = r.PathValue("messageId"), r.PathValue("conversationId")
	m.download.attachmentID = r.PathValue("attachmentId")
	if m.scope.writeTable == metaMessages && !m.scope.teamRead {
		switch method {
		case http.MethodPatch:
			m.change.Action = "patch"
		case http.MethodPost:
			if m.scope.content {
				m.change.Action = "content"
			} else {
				m.change.Action = "move"
			}
		case http.MethodDelete:
			m.change.Action = "delete"
			query := r.URL.Query()
			m.change.Permanently = query.Get("permanently") == "true"
			m.change.SourceProviderFolderID = query.Get("sourceProviderFolderId")
		}
	}
	if m.scope.settings != "" {
		m.settings.name = r.PathValue("providerName")
		m.settings.revision = r.URL.Query().Get("revision")
	}
	m.syncRunID = r.PathValue("syncRunId")
	m.job = jobMutation{service:b.service, submissionID:r.PathValue("submissionId")}
	return m
}
func (b *Binding) Providers(ctx context.Context) (any, error) {
	s := b.service
	var names []string
	entries, err := s.loadProviders(ctx, &names)
	if err != nil {
		return nil, err
	}
	configs := make([]obj, 0, len(names))
	for _, name := range names {
		entry := entries[name]
		item := obj{"name": name, "type": entry["type"]}
		if title, ok := entry["title"].(string); ok {
			item["title"] = title
		}
		if entry["enabled"] == false {
			item["enabled"] = false
		}
		configs = append(configs, item)
	}
	return configs, nil
}

func (b *Binding) ProviderDefinitions() []obj {
	custom := []obj{}
	for _, p := range b.service.MailProviders.List() {
		if providerLabel(p.Type) == "" {
			custom = append(custom, obj{"type": p.Type, "label": p.Label, "capabilities": p.Capabilities})
		}
	}
	return custom
}


