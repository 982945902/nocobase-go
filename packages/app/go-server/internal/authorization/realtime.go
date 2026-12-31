package authorization

import (
	"context"
	"log/slog"

	"nocobase.local/server/internal/realtime"
)

const (
	PermissionsChangedTopic       = "authorization:permissions-changed"
	GlobalPermissionsChangedTopic = "authorization:permissions-changed:global"
)

// RegisterRealtime defines the topics used by the client's permission provider.
func (s *Service) RegisterRealtime(service *realtime.Service) error {
	user, err := service.DefineTopic(PermissionsChangedTopic, realtime.TopicOptions{Audience: realtime.AudienceUser})
	if err != nil {
		return err
	}
	_, err = service.DefineTopic(GlobalPermissionsChangedTopic, realtime.TopicOptions{Audience: realtime.AudiencePublic})
	if err != nil {
		user.Close()
		return err
	}
	s.mu.Lock()
	s.sockets = service
	s.mu.Unlock()
	return nil
}

// NotifyUserPermissionsChanged adapts the user administration post-commit hook.
func (s *Service) NotifyUserPermissionsChanged(userID string) {
	s.NotifyPermissionsChanged(context.Background(), Subject{Type: UserPrincipal, ID: userID})
}

// NotifyPermissionsChanged publishes after a successful database commit. A non-user
// assignment can affect users through membership and refreshes every subscriber.
func (s *Service) NotifyPermissionsChanged(ctx context.Context, subjects ...Subject) {
	if len(subjects) == 0 {
		return
	}
	s.mu.RLock()
	sockets := s.sockets
	s.mu.RUnlock()
	if sockets == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	payload := struct {
		Type string `json:"type"`
	}{Type: "permissions-changed"}
	users := make(map[string]struct{})
	global := false
	for _, subject := range subjects {
		if subject.Type != UserPrincipal {
			global = true
			continue
		}
		if _, seen := users[subject.ID]; seen {
			continue
		}
		users[subject.ID] = struct{}{}
		if _, err := sockets.Publish(ctx, PermissionsChangedTopic, payload, realtime.PublishOptions{UserID: subject.ID}); err != nil {
			slog.WarnContext(ctx, "Publish user permissions change", "error", err)
		}
	}
	if global {
		if _, err := sockets.Publish(ctx, GlobalPermissionsChangedTopic, payload); err != nil {
			slog.WarnContext(ctx, "Publish global permissions change", "error", err)
		}
	}
}
