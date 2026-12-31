package notification

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
	"nocobase.local/server/internal/authentication"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/users"
)

const resetKind = "auth.passwordReset"
const verificationKind = "auth.emailVerification"
const emailChangeKind = "auth.changeEmailConfirmation"
const invitationKind = "users.invitation"

var accountMailTemplates = map[string]map[string]map[string]string{
	resetKind: {"en-US": {
		"title": "Reset your password",
		"body":  "Use this link to reset your password:\n{{url}}",
	}},
	verificationKind: {"en-US": {
		"title": "Verify your email address",
		"body":  "Use this link to verify your email address:\n{{url}}",
	}},
	emailChangeKind: {"en-US": {
		"title": "Confirm your email address change",
		"body":  "Use this link to confirm your email address change:\n{{url}}",
	}},
}

const invitationContributor = "@nocobase/app-plugin-users"

func invitationText(key, value string) localizedText {
	return localizedText{invitationContributor, "notificationTemplates.invitation." + key, value}
}

func registerInvitationKind(r *Registry) {
	_ = r.RegisterKind(Kind{
		ID: invitationKind, Contributor: invitationContributor, CategoryKey: "accounts",
		ContributorLabel: invitationText("contributor", "Users"),
		Category:         invitationText("category", "Accounts"),
		Name:             invitationText("name", "User invitation"),
		Trigger:          invitationText("trigger", "An administrator invites someone, or resends an invitation, with email selected."),
		Recipients:       invitationText("recipients", "The person being invited, at the email address entered for them."),
		BusinessRule:     invitationText("businessRule", "Sent every time an invitation is created or resent with email selected. There is no separate switch to turn it off."),
		LanguagePolicy:   invitationText("languagePolicy", "Written in one language, chosen when inviting: the inviter's interface language unless another is picked. Resending keeps it. If that language has no email text, the email shows the application's default language and English."),
		Locales:          []string{"en-US", "zh-CN", "zh-TW", "ja-JP", "es-ES", "pt-BR", "fr-FR", "de-DE", "vi-VN", "id-ID", "ru-RU", "ko-KR"},
		Channels:         map[string]string{"email": "sender"},
		Templates: map[string]map[string]map[string]string{"email": {"en-US": {
			"title": "You’re invited",
			"body":  "{{inviter}} invited you to the application.\n{{items}}\nAccept the invitation before {{date}}:\n{{url}}",
		}}},
		Variables: map[string]any{"url": "https://example.invalid/notification/synthetic", "name": "Sample user", "app": "Sample workspace", "inviter": "Sample administrator", "items": "Sample member role", "date": "2030-01-01 00:00 UTC", "newEmail": "sample@example.invalid"},
		VariableMetadata: []map[string]any{
			{"name": "app", "description": invitationText("variables.app", "Application name")},
			{"name": "inviter", "description": invitationText("variables.inviter", "Name of the person who sent the invitation")},
			{"name": "items", "description": invitationText("variables.items", "Roles or access the invitation grants")},
			{"name": "date", "description": invitationText("variables.date", "When the invitation expires, in the email's language and in UTC")},
			{"name": "url", "description": invitationText("variables.url", "Link for accepting the invitation; the preview uses a fake link")},
		},
	})
}

func (s *Service) invitationEmailSelection(ctx context.Context, data storedSettings) (name string, mailer bool, err error) {
	if cfg := s.options.AccountMailConfig; cfg != nil {
		selected := cfg.Setting("users.invitations.mailer")
		value := selected.Value
		if cfg.StoreEnabled() && !selected.Locked && selected.Source != "env" {
			snapshot, err := config.LoadStore(ctx, s.db, []string{"users.invitations.mailer"})
			if err != nil {
				return "", false, err
			}
			if entry, ok := snapshot.Entries["users.invitations.mailer"]; ok && !entry.Sealed {
				var stored *string
				if err := json.Unmarshal(entry.Value, &stored); err != nil {
					return "", false, errors.New("stored invitation mailer name is invalid")
				}
				value = nil
				if stored != nil {
					value = *stored
				}
			}
		}
		if name, ok := value.(string); ok {
			return name, true, nil
		}
		if name, ok := cfg.Setting("users.invitations.emailChannel").Value.(string); ok {
			return name, false, nil
		}
	}
	if name := s.defaultAccountMailer(data); name != "" {
		return name, true, nil
	}
	if name := s.options.DefaultEmailChannel; name != "" {
		return name, false, nil
	}
	return "system-email", false, nil
}

func (s *Service) invitationChannelView(ctx context.Context, data storedSettings, channels map[string]Channel) (map[string]any, error) {
	name, mailer, err := s.invitationEmailSelection(ctx, data)
	if err != nil {
		return nil, err
	}
	var configured bool
	var enabled any
	if mailer {
		if entry := s.namedAccountMailer(data, name); entry != nil {
			configured, enabled = true, entry["enabled"] != false
		}
	} else if channel, ok := channels[name]; ok {
		configured, enabled = true, channel.Enabled
	}
	return map[string]any{
		"name": name, "type": "email", "configured": configured, "enabled": enabled,
		"label":     invitationText("channel", "Invitation email sender"),
		"typeLabel": localizedText{"@nocobase/app-plugin-notification", "templates.channelTypes.email", "Email"},
	}, nil
}

func (s *Service) mailChannel(data storedSettings) (Channel, bool) {
	channels := s.channels(data)
	enabled := func(c Channel) bool {
		return c.Enabled && s.registry.transport(c.Type) != nil && s.registry.family(c.Type) == "email"
	}
	if name := s.options.DefaultEmailChannel; name != "" {
		c := channels[name]
		return c, enabled(c)
	}
	if data.DefaultMailer != "" {
		for _, name := range keys(channels) {
			c := channels[name]
			if enabled(c) && text(c.Config["mailer"]) == data.DefaultMailer {
				return c, true
			}
		}
	}
	for _, name := range keys(channels) {
		c := channels[name]
		if enabled(c) {
			return c, true
		}
	}
	return Channel{}, false
}

func (s *Service) CanSendEmail(ctx context.Context) (bool, error) {
	data, _, err := s.settings(ctx)
	if err != nil {
		return false, err
	}
	_, ok := s.mailChannel(data)
	return ok, nil
}

// AccountMailers returns the default mailer name and provider names without credentials.
func (s *Service) AccountMailers(ctx context.Context) (string, map[string]string, error) {
	data, _, err := s.settings(ctx)
	if err != nil {
		return "", nil, err
	}
	return s.defaultAccountMailer(data), s.accountMailerProviders(data), nil
}

func (s *Service) accountMailerProviders(data storedSettings) map[string]string {
	mailers := map[string]string{}
	if cfg := s.options.AccountMailConfig; cfg != nil {
		configured, _ := cfg.Setting("mailers").Value.(map[string]any)
		for name, value := range configured {
			if entry, ok := value.(map[string]any); ok {
				mailers[name] = text(entry["provider"])
			}
		}
	}
	for name := range data.Mailers {
		entry := s.namedAccountMailer(data, name)
		mailers[name] = text(entry["provider"])
	}
	return mailers
}

func (s *Service) defaultAccountMailer(data storedSettings) string {
	if cfg := s.options.AccountMailConfig; cfg != nil {
		setting := cfg.Setting("mailers.default")
		if data.DefaultMailer == "" || setting.Locked || setting.Source == "env" {
			return text(setting.Value)
		}
	}
	return data.DefaultMailer
}

func (s *Service) namedAccountMailer(data storedSettings, name string) map[string]any {
	if cfg := s.options.AccountMailConfig; cfg != nil {
		setting := cfg.Setting("mailers." + name)
		if setting.Locked || setting.Source == "env" || data.Mailers[name] == nil {
			configured, _ := setting.Value.(map[string]any)
			return configured
		}
	}
	return data.Mailers[name]
}

func (s *Service) accountMailChannel(ctx context.Context, data storedSettings, invitation bool) (Channel, error) {
	cfg := s.options.AccountMailConfig
	if cfg == nil {
		channel, _ := s.mailChannel(data)
		return channel, nil
	}
	if invitation {
		name, mailer, err := s.invitationEmailSelection(ctx, data)
		if err != nil {
			return Channel{}, err
		}
		if mailer {
			return mailerChannel(name, s.namedAccountMailer(data, name)), nil
		}
		return s.legacyAccountMailChannel(data, name), nil
	}
	path, legacyPath := "auth.passwordReset.mailer", "auth.passwordReset.emailChannel"
	selected := cfg.Setting(path)
	name := text(selected.Value)
	if cfg.StoreEnabled() && !selected.Locked && selected.Source != "env" {
		snapshot, err := config.LoadStore(ctx, s.db, []string{path})
		if err != nil {
			return Channel{}, err
		}
		if value, exists := snapshot.Entries[path]; exists && !value.Sealed {
			if err := json.Unmarshal(value.Value, &name); err != nil {
				return Channel{}, errors.New("stored account mailer name is invalid")
			}
		}
	}
	if name != "" {
		return mailerChannel(name, s.namedAccountMailer(data, name)), nil
	}
	if inline, ok := cfg.Setting("auth.email").Value.(map[string]any); ok {
		return mailerChannel("auth.email", inline), nil
	}
	legacy := text(cfg.Setting(legacyPath).Value)
	if legacy == "" {
		if name := s.defaultAccountMailer(data); name != "" {
			return mailerChannel(name, s.namedAccountMailer(data, name)), nil
		}
		legacy = "system-email"
	}
	return s.legacyAccountMailChannel(data, legacy), nil
}

func mailerChannel(name string, entry map[string]any) Channel {
	kind := text(entry["provider"])
	if (kind != "smtp" && kind != "resend") || entry["enabled"] == false {
		return Channel{}
	}
	return Channel{Name: name, Type: kind, Enabled: true, Config: entry}
}

func (s *Service) legacyAccountMailChannel(data storedSettings, legacy string) Channel {
	channel := s.channels(data)[legacy]
	if !channel.Enabled || s.registry.family(channel.Type) != "email" {
		return Channel{}
	}
	if channel.Type == "email" {
		name := text(channel.Config["mailer"])
		if name == "" {
			name = s.defaultAccountMailer(data)
		}
		return mailerChannel(name, s.namedAccountMailer(data, name))
	}
	return channel
}

func (s *Service) accountMailTransport(channel Channel) Transport {
	if channel.Type == "" || !channel.Enabled {
		return nil
	}
	transport := s.registry.transport(channel.Type)
	if valid, ok := transport.(interface {
		ValidateConfig(string, map[string]any) error
	}); ok && valid.ValidateConfig(channel.Type, channel.Config) != nil {
		return nil
	}
	return transport
}

// CanSendAccountMail reports whether reset and verification senders are available now.
func (s *Service) CanSendAccountMail(ctx context.Context) (bool, error) {
	data, _, err := s.settings(ctx)
	if err != nil {
		return false, err
	}
	channel, err := s.accountMailChannel(ctx, data, false)
	return s.accountMailTransport(channel) != nil, err
}

func (s *Service) sendMail(ctx context.Context, kindID, to, locale string, vars map[string]any) error {
	data, _, err := s.settings(ctx)
	if err != nil {
		return err
	}
	channel, err := s.accountMailChannel(ctx, data, kindID == invitationKind)
	if err != nil {
		return err
	}
	transport := s.accountMailTransport(channel)
	if transport == nil {
		return errors.New("notification email delivery is not configured")
	}
	kind, ok := s.registry.kind(kindID)
	if templates := accountMailTemplates[kindID]; templates != nil {
		kind, ok = Kind{ID: kindID, Templates: map[string]map[string]map[string]string{"email": templates}}, true
	}
	if !ok {
		return errors.New("notification email template is not registered")
	}
	if locale == "" {
		locale = s.options.DefaultLocale
	}
	_, defaults, overrides, _ := s.edition(data, kind, "email", locale)
	for field, override := range overrides {
		defaults[field] = override
	}
	subject := renderTemplate(defaults["title"], vars)
	body := renderTemplate(defaults["body"], vars)
	id := uuid.NewString()
	message := map[string]any{"to": to, "subject": subject, "text": body}
	return transport.Send(ctx, Delivery{ID: id, NotificationID: id, IdempotencyKey: id, Channel: channel, Recipient: to, Message: message})
}

func (s *Service) sendAccountMail(ctx context.Context, kind string, mail authentication.AccountEmail) error {
	return s.sendMail(ctx, kind, mail.Email, "", map[string]any{"url": mail.URL, "name": mail.Name, "newEmail": mail.NewEmail})
}

func (s *Service) SendPasswordReset(ctx context.Context, mail authentication.AccountEmail) error {
	return s.sendAccountMail(ctx, resetKind, mail)
}
func (s *Service) SendEmailVerification(ctx context.Context, mail authentication.AccountEmail) error {
	return s.sendAccountMail(ctx, verificationKind, mail)
}
func (s *Service) SendChangeEmailConfirmation(ctx context.Context, mail authentication.AccountEmail) error {
	return s.sendAccountMail(ctx, emailChangeKind, mail)
}
func (s *Service) SendInvitation(ctx context.Context, mail users.InvitationMail) error {
	return s.sendMail(ctx, invitationKind, mail.To, mail.Locale, map[string]any{"url": mail.URL, "inviter": mail.InviterName, "items": strings.Join(mail.Summary, "\n"), "date": mail.ExpiresAt, "app": "NocoBase"})
}
