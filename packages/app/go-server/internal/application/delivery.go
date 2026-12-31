package application

import (
	"context"
	"fmt"
	"nocobase.local/server/internal/approvals"
	"nocobase.local/server/internal/inapp"
	"nocobase.local/server/internal/notification"
	"nocobase.local/server/internal/notifyproviders"
	"nocobase.local/server/internal/provider"
	"nocobase.local/server/internal/realtime"
	"nocobase.local/server/internal/webpush"
)

func (a *Application) bootDelivery(ctx context.Context, _ *provider.Scope) error {
	cfg := a.cfg

	a.inbox = inapp.NewStore(a.db, func(ctx context.Context, userID string, event inapp.ChangeEvent) error {
		_, err := a.sockets.Publish(ctx, inapp.RealtimeTopic, event, realtime.PublishOptions{UserID: userID})
		return err
	})
	registry := notification.NewRegistry()
	channels := map[string]notification.Channel{"webPush": {Name: "webPush", Type: webpush.Type, Enabled: true, Config: map[string]any{"provider": webpush.Type}}}
	configured, _ := cfg.Setting("notification.channels").Value.(map[string]any)
	for name, raw := range configured {
		settings, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("invalid notification channel %q", name)
		}
		kind, err := notifyproviders.DeploymentChannel(cfg, name, settings)
		if err != nil {
			return fmt.Errorf("invalid notification channel %q: %w", name, err)
		}
		if kind == "" {
			delete(channels, name)
			continue
		}
		enabled := true
		if v, exists := settings["enabled"]; exists {
			enabled, ok = v.(bool)
			if !ok {
				return fmt.Errorf("invalid enabled flag on notification channel %q", name)
			}
		}
		channels[name] = notification.Channel{Name: name, Type: kind, Enabled: enabled, Config: settings}
	}
	a.notices = notification.New(a.db, registry, nil, notification.Options{
		ProviderTransport: notifyproviders.New(func(ctx context.Context, name string) (map[string]any, error) {
			data, err := a.notices.ResolveMailer(ctx, name)
			if data != nil || err != nil {
				return data, err
			}
			if name == "" {
				name, _ = cfg.Setting("mailers.default").Value.(string)
			}
			mailers, _ := cfg.Setting("mailers").Value.(map[string]any)
			data, _ = mailers[name].(map[string]any)
			return data, nil
		}),
		SecretKeys: cfg.SecretKeys, Channels: channels, DefaultLocale: cfg.DefaultLocale, AccountMailConfig: &cfg,
		ChannelOrder: append([]string{"webPush"}, cfg.NotificationChannelOrder()...),
	})
	if cfg.HasPlugin("approvals") {
		for _, kind := range approvals.NoticeKinds() {
			if err := registry.RegisterKind(kind); err != nil {
				return err
			}
		}
	}

	if cfg.HasPlugin(webpush.PackageName) {
		var err error
		a.push, err = webpush.NewAppService(a.db, cfg.App.PublicBasePath, cfg)
		return err
	}
	return nil
}

