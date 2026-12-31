package application

import (
	"context"
	"crypto/rand"
	"testing"
	"time"

	"nocobase.local/server/internal/demomode"
)

func TestPostgresDemoDataset(t *testing.T) {
	ctx := t.Context()
	phrase, secret := rand.Text(), rand.Text()
	cfg, password := stagePostgresPlugins(t, `{"demoMode":{"enabled":true,"resetPassphrase":"`+phrase+`"}}`, "app-plugin-demo-mode")
	app, err := Start(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := app.Close(); err != nil {
			t.Error(err)
		}
	}()
	ready, release := make(chan struct{}, 1), make(chan struct{})
	defer close(release)
	const user = "demoeditor"
	err = app.demo.RegisterDataset(demomode.Dataset{ID: "editors", Languages: []string{"en-US", "zh-CN"},
		Accounts: func(lang string) []demomode.Account {
			return []demomode.Account{{Username: user, Name: lang, Role: "Editor", Password: secret}}
		},
		Generate: func(ctx context.Context, op *demomode.DatasetOperation) error {
			if err := op.Progress(ctx, 0.5); err != nil {
				return err
			}
			ready <- struct{}{}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-release:
			}
			_, err := op.CreateAccount(ctx, demomode.AccountSpec{Username: user, Name: op.Language, Email: "editor@example.invalid", Password: secret})
			return err
		}, Clear: func(ctx context.Context, op *demomode.DatasetOperation) error { return op.Progress(ctx, 1) },
	})
	if err != nil {
		t.Fatal(err)
	}
	send := pluginRequests(t, &app)
	admin := send(nil, "POST", "auth/sign-in/username", `{"username":"testroot","password":"`+password+`"}`, 200, nil)
	visitor := send(nil, "POST", "demoMode/accounts/signInDefault", "", 200, nil)
	const route = "demoMode/data"
	type view struct {
		State, Language               string
		Available, CanManage, Present bool
		Accounts                      []demomode.Account
		AccountsByLanguage            map[string][]demomode.Account
		Importing                     *struct{ Percent int }
		Counts                        map[string]int
	}
	read := func(session pluginSession, managed bool) view {
		t.Helper()
		var result struct{ Data view }
		send(session, "GET", route, "", 200, &result)
		v := result.Data
		expected := ""
		if managed {
			expected = secret
		}
		if !v.Available || v.CanManage != managed || len(v.AccountsByLanguage) != 2 {
			t.Fatal("incorrect demo visibility")
		}
		for _, lang := range []string{"en-US", "zh-CN"} {
			list := v.AccountsByLanguage[lang]
			if len(list) != 1 || list[0].Password != expected || list[0].Name != lang {
				t.Fatal("wrong per-language credential visibility")
			}
		}
		if v.Present && (v.State != "ready" || v.Language != "zh-CN" || len(v.Accounts) != 1 || v.Accounts[0].Password != expected || v.Accounts[0].Username != user || v.Counts["accounts"] != 1) {
			t.Fatal("wrong ready dataset projection")
		}
		return v
	}
	wait := func(percent int) {
		t.Helper()
		select {
		case <-ready:
		case <-time.After(4 * time.Second):
			t.Fatal("generation did not start")
		}
		if v := read(visitor, false); v.Importing == nil || v.Importing.Percent != percent || v.Present {
			t.Fatal("wrong generation progress")
		}
		send(admin, "POST", route+"/clear", "", 400, nil)
		send(admin, "PUT", "demoMode/configuration/collections", `{"expectedRevision":0,"value":[]}`, 400, nil)
		release <- struct{}{}
		for until := time.Now().Add(5 * time.Second); ; {
			v := read(admin, true)
			if v.Present {
				break
			}
			if v.State == "failed" || time.Now().After(until) {
				t.Fatalf("generation state %q", v.State)
			}
			time.Sleep(20 * time.Millisecond)
		}
		read(visitor, false)
	}
	read(admin, true)
	read(visitor, false)
	send(visitor, "POST", route+"/import", `{}`, 403, nil)
	send(admin, "POST", route+"/import", `{"language":"fr"}`, 400, nil)
	send(admin, "POST", route+"/import", `{"language":"zh-CN"}`, 200, nil)
	wait(50)
	send(admin, "POST", route+"/import", `{}`, 409, nil)
	send(visitor, "POST", route+"/reset", `{}`, 403, nil)
	send(visitor, "POST", route+"/resetWithPassphrase", `{"password":"wrong"}`, 400, nil)
	send(visitor, "POST", route+"/resetWithPassphrase", `{"password":"`+phrase+`"}`, 200, nil)
	wait(65)
	send(nil, "POST", "demoMode/accounts/"+user+"/signIn", "", 200, nil)
	send(admin, "POST", route+"/clear", "", 200, nil)
	if v := read(admin, true); v.Present || len(v.Accounts) != 0 || v.Importing != nil {
		t.Fatal("clear did not retire demo data")
	}
	send(nil, "POST", "demoMode/accounts/"+user+"/signIn", "", 404, nil)
	var retired, active bool
	if err := app.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM "user" WHERE username=? AND disabled_at IS NOT NULL),EXISTS(SELECT 1 FROM "user" WHERE username='testroot' AND disabled_at IS NULL)`, user).Scan(&retired, &active); err != nil || !retired || !active {
		t.Fatal("clear did not isolate dataset-owned identities")
	}
}
