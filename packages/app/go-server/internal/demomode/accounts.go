package demomode

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
)

type visitorAccount struct {
	id         string
	Username   string   `json:"username"`
	Name       string   `json:"name"`
	Role       string   `json:"role"`
	RoleTitles []string `json:"roleTitles,omitempty"`
	Current    bool     `json:"current"`
}

func (s *Service) accountsEnabled() bool { return s.Enabled() && s.quickSignIn }

const eligibleAccountUser = `u."disabled_at" IS NULL AND u."deleted_at" IS NULL AND u."kind"='person'`
const accountOrder = ` ORDER BY u."created_at", u."id"`
const accountLogin = `COALESCE(NULLIF(u."username",''),u."email")`

type accountUser struct {
	ID       string  `json:"id"`
	Username *string `json:"username"`
	Email    string  `json:"email"`
	Name     string  `json:"name"`
}

func (u accountUser) login() string {
	if u.Username != nil && *u.Username != "" {
		return *u.Username
	}
	return u.Email
}

func (s *Service) eligibleUsers(ctx context.Context) ([]accountUser, error) {
	users := []accountUser{}
	if !s.accountsEnabled() {
		return users, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT u."id", u."username", u."email", u."name" FROM "user" u WHERE `+eligibleAccountUser+accountOrder)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var u accountUser
		if err := rows.Scan(&u.ID, &u.Username, &u.Email, &u.Name); err != nil {
			return nil, err
		}
		users = append(users, u)
	}
	return users, rows.Err()
}

type accountTarget struct {
	ID       string `json:"id"`
	Username string `json:"username"`
}

func (s *Service) defaultAccount(ctx context.Context, root, current string) (accountTarget, error) {
	var target accountTarget
	if !s.accountsEnabled() || root == "" || current != "" {
		return target, nil
	}
	query := `SELECT u."id", ` + accountLogin + ` FROM "user" u WHERE ` + eligibleAccountUser + `
		AND EXISTS (SELECT 1 FROM "authorization_permission_set_assignments" a
		JOIN "authorization_permission_sets" p ON p."key"=a."permission_set_key"
		WHERE a."subject_type"='user' AND a."subject_id"=u."id" AND p."key"=?)` + accountOrder
	err := s.db.QueryRowContext(ctx, s.firstRow(query), root).Scan(&target.ID, &target.Username)
	if err == sql.ErrNoRows {
		return accountTarget{}, nil
	}
	return target, err
}

type accountLabel struct {
	Username string `json:"username"`
	Role     string `json:"role"`
}

func (s *Service) accountLabels(ctx context.Context) ([]accountLabel, error) {
	labels := []accountLabel{}
	if s.dataset == nil || s.dataset.Accounts == nil {
		return labels, nil
	}
	r, err := s.getDataset(ctx)
	if err != nil || r.state != "ready" || !r.lang.Valid {
		return labels, err
	}
	var present int
	err = s.db.QueryRowContext(ctx, s.firstRow(`SELECT 1 FROM "demo_mode_records" WHERE "dataset_id"=? AND "collection"=?`), s.dataset.ID, trackedUser).Scan(&present)
	if err == sql.ErrNoRows {
		return labels, nil
	}
	if err != nil {
		return nil, err
	}
	for _, account := range s.dataset.Accounts(r.lang.String) {
		labels = append(labels, accountLabel{Username: account.Username, Role: account.Role})
	}
	return labels, nil
}

func (s *Service) applyAccountRoles(ctx context.Context, root string, accounts []visitorAccount) error {
	items, err := s.accountLabels(ctx)
	if err != nil {
		return err
	}
	labels := make(map[string]string, len(items))
	for _, item := range items {
		labels[item.Username] = strings.TrimSpace(item.Role)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT a."subject_id", s."key", s."title" FROM "authorization_permission_set_assignments" a JOIN "authorization_permission_sets" s ON s."key"=a."permission_set_key" WHERE a."subject_type"='user' ORDER BY s."key"`)
	if err != nil {
		return err
	}
	defer rows.Close()
	titles := make(map[string][]string)
	unrestricted := make(map[string]string)
	for rows.Next() {
		var user, key string
		var title sql.NullString
		if err := rows.Scan(&user, &key, &title); err != nil {
			return err
		}
		text := strings.TrimSpace(title.String)
		if text == "" {
			text = key
		}
		if key == root {
			unrestricted[user] = text
		}
		if !slices.Contains(titles[user], text) {
			titles[user] = append(titles[user], text)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range accounts {
		account := &accounts[i]
		if label := labels[account.Username]; label != "" {
			account.Role = label
			continue
		}
		if title := unrestricted[account.id]; title != "" {
			account.RoleTitles = []string{title}
		} else {
			account.RoleTitles = titles[account.id]
		}
		account.Role = strings.Join(account.RoleTitles, ", ")
	}
	return nil
}

func (s *Service) registerAccounts(mux *http.ServeMux, h *host.Host) {
	if h.Principal == nil || s.IssueVisitorSession == nil {
		return
	}
	const base = "/api/demoMode/accounts"
	current := func(r *http.Request) string {
		principal, err := h.Principal(r)
		if err != nil {
			return ""
		}
		return principal.ID
	}
	root := ""
	if h.Authz != nil {
		root = h.Authz.RootPermissionSet()
	}
	list := func(r *http.Request) ([]visitorAccount, error) {
		users, err := s.eligibleUsers(r.Context())
		if err != nil {
			return nil, err
		}
		accounts := make([]visitorAccount, len(users))
		if len(users) == 0 {
			return accounts, nil
		}
		currentID := current(r)
		for i, user := range users {
			accounts[i] = visitorAccount{id: user.ID, Username: user.login(), Name: user.Name, Current: user.ID == currentID}
		}
		return accounts, s.applyAccountRoles(r.Context(), root, accounts)
	}
	mux.HandleFunc("GET "+base, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		accounts, err := list(r)
		if err != nil {
			return err
		}
		w.Header().Set("Content-Type", "application/json")
		return json.NewEncoder(w).Encode(map[string]any{"data": accounts, "meta": map[string]int{"total": len(accounts)}})
	}))
	mux.HandleFunc("POST "+base+"/{username}/signIn", apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		name := r.PathValue("username")
		if len(name) == 0 || len(name) > 320 {
			return demoError(apierror.InvalidArgument, "DEMO_ACCOUNT_NOT_FOUND", "Invalid demo account name.")
		}
		accounts, err := list(r)
		if err != nil {
			return err
		}
		for _, account := range accounts {
			if account.Username == name {
				ok, err := s.IssueVisitorSession(w, r, account.id)
				if err == nil && ok {
					account.Current = true
					writeData(w, account)
				}
				return err
			}
		}
		return accountNotFound(name)
	}))
	mux.HandleFunc("POST "+base+"/signInDefault", apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		target, err := s.defaultAccount(r.Context(), root, current(r))
		if err != nil {
			return err
		}
		if target.ID == "" {
			writeData(w, map[string]bool{"signedIn": false})
			return nil
		}
		ok, err := s.IssueVisitorSession(w, r, target.ID)
		if err == nil && ok {
			writeData(w, map[string]bool{"signedIn": true})
		}
		return err
	}))
}

func accountNotFound(username string) error {
	return demoError(apierror.NotFoundStatus, "DEMO_ACCOUNT_NOT_FOUND", "No account "+username+" can be entered.")
}
