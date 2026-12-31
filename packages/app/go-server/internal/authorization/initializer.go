package authorization

import (
	"context"
	"database/sql"
	"errors"

	"nocobase.local/server/internal/realtime"
)

type InitialAssignment struct {
	ID            string  `json:"id"`
	Subject       Subject `json:"subject"`
	PermissionSet string  `json:"permissionSet"`
}

func (s *Service) BindProvider(sockets *realtime.Service, initialize func(context.Context, string, string) (InitialAssignment, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.initialize != nil || s.sockets != nil || initialize == nil {
		return errors.New("invalid authorization provider registration")
	}
	s.initialize = initialize
	s.sockets = sockets
	return nil
}

func (s *Service) InitialMember(ctx context.Context, tx *sql.Tx, id string) (InitialAssignment, error) {
	expected := InitialAssignment{ID: "user:" + id + ":" + MemberSet, Subject: Subject{Type: UserPrincipal, ID: id}, PermissionSet: MemberSet}
	if s == nil {
		return expected, nil
	}
	s.mu.RLock()
	initialize := s.initialize
	s.mu.RUnlock()
	if initialize == nil {
		return expected, nil
	}
	var key string
	if err := tx.QueryRowContext(ctx, `SELECT "key" FROM "authorization_permission_sets" WHERE "key" = ?`, MemberSet).Scan(&key); err != nil {
		return InitialAssignment{}, err
	}
	assignment, err := initialize(ctx, id, key)
	if err != nil {
		return InitialAssignment{}, err
	}
	if assignment != expected {
		return InitialAssignment{}, errors.New("invalid default permission set assignment")
	}
	return assignment, nil
}

func (s *Service) InitializePerson(ctx context.Context, tx *sql.Tx, id string, now any) error {
	a, err := s.InitialMember(ctx, tx, id)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO "authorization_permission_set_assignments"
 ("id", "subject_type", "subject_id", "permission_set_key", "created_at", "updated_at")
 VALUES (?, ?, ?, ?, ?, ?)`, a.ID, a.Subject.Type, a.Subject.ID, a.PermissionSet, now, now)
	return err
}
