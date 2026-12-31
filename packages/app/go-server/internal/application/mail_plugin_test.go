package application

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/secrets"
)

type mailPluginData[T any] struct {
	Data T
}

func TestPostgresMailPlugin(t *testing.T) {
	const settings = `{"mail":{"providers":{
		"demo":{"type":"mail-example"},
		"demo-microsoft":{"type":"mail-example-microsoft"},
		"demo-imap-smtp":{"type":"mail-example-imap-smtp"}
	}}}`
	cfg, password := stagePostgresPlugins(t, settings, "app-plugin-mail-example")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	app, err := Start(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if app != nil {
			if err := app.Close(); err != nil {
				t.Error(err)
			}
		}
	}()
	request := pluginRequests(t, &app)
	signIn := func(username, password string) pluginSession {
		t.Helper()
		return request(nil, "POST", "auth/sign-in/username", fmt.Sprintf(`{"username":%q,"password":%q}`, username, password), 200, nil)
	}
	owner := signIn("testroot", password)
	peerPassword := rand.Text()
	var peerReply struct{ User struct{ ID string } }
	peer := request(nil, "POST", "auth/sign-up/email", fmt.Sprintf(`{"name":"Mail Peer","username":"mailpeer","email":"peer@example.test","password":%q}`, peerPassword), 200, &peerReply)
	if peerReply.User.ID == "" {
		t.Fatal("sign-up did not return the peer user's ID")
	}

	// Give the peer access to the workspace so the cross-user requests exercise mailbox ownership checks.
	const permissionSets = "authorization/permissionSets"
	request(owner, "POST", permissionSets, `{"key":"mail-acceptance-reader","title":"Mail acceptance reader","grants":[{"resource":{"type":"resource","id":"mail.workspace"},"actions":[{"action":"use"}]}]}`, 201, nil)
	request(owner, "POST", permissionSets+"/mail-acceptance-reader/assignments", fmt.Sprintf(`{"subject":{"type":"user","id":%q}}`, peerReply.User.ID), 201, nil)

	type address struct{ Address string }
	type provider struct {
		Name, Type, Label string
		Configured        bool
		Capabilities      map[string]bool
	}
	type account struct {
		ID, Address, DisplayName, Status string
		Provider                         provider
	}
	type message struct {
		ID, AccountID, ProviderMessageID, InternetMessageID, Subject, Text string
		Read, Starred                                                      *bool
		HasAttachments                                                     bool
		From                                                               address
		To                                                                 []address
		Attachments                                                        []struct {
			ID, ProviderAttachmentID, FileName, ContentType string
			Size                                            int
		}
	}
	type job struct {
		ID, AccountID, Status, Mode, ProviderMessageID, Subject string
		HistoryComplete                                         bool
		Error                                                   json.RawMessage
	}
	profiles := []struct {
		name, typ, label, address, displayName string
	}{
		{"demo", "mail-example", "Gmail Demo Mail", "sam@example.test", "Sam Demo"},
		{"demo-microsoft", "mail-example-microsoft", "Microsoft 365 Demo Mail", "alex-microsoft@example.test", "Alex Demo"},
		{"demo-imap-smtp", "mail-example-imap-smtp", "IMAP/SMTP Demo Mail", "casey-imap@example.test", "Casey Demo"},
	}

	assertProviders := func() {
		t.Helper()
		var providers mailPluginData[[]provider]
		request(owner, "GET", "me/mail/providers", "", 200, &providers)
		for _, profile := range profiles {
			var found provider
			for _, item := range providers.Data {
				if item.Name == profile.name {
					found = item
					break
				}
			}
			if found.Type != profile.typ || found.Label != profile.label || !found.Configured || !found.Capabilities["receive"] || !found.Capabilities["send"] || !found.Capabilities["folders"] || found.Capabilities["pushNotifications"] {
				t.Fatalf("provider %s: unexpected registry metadata %+v", profile.name, found)
			}
		}
	}
	request(nil, "GET", "me/mail/providers", "", 401, nil)
	func() {
		tx, err := app.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err = tx.ExecContext(ctx, "LOCK TABLE mail_account_removals IN ACCESS EXCLUSIVE MODE"); err != nil {
			t.Fatal(err)
		}
		limit := time.NewTimer(5 * time.Second)
		defer limit.Stop()
		tick := time.NewTicker(25 * time.Millisecond)
		defer tick.Stop()
		for {
			var waiting bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pg_locks WHERE relation='mail_account_removals'::regclass AND database=(SELECT oid FROM pg_database WHERE datname=current_database()) AND NOT granted)").Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting {
				break
			}
			select {
			case <-limit.C:
				t.Fatal("removal worker did not reach the locked queue")
			case <-tick.C:
			}
		}
		assertProviders()
	}()

	const accountsPath = "me/mail/accounts"
	initialDate := time.Now().UTC().AddDate(0, 0, -30).Format(time.RFC3339)
	connectBody := func(typ, name, address, displayName string) string {
		return fmt.Sprintf(`{"type":%q,"name":%q,"address":%q,"displayName":%q,"password":%q,"initialSyncReceivedAfter":%q}`, typ, name, address, displayName, rand.Text(), initialDate)
	}
	request(owner, "POST", accountsPath+"/connect", `{"type":"mail-example","name":"demo","address":"sam@example.test","initialSyncReceivedAfter":"2026-01-01T00:00:00Z"}`, 400, nil)
	var unavailable apierror.Body
	request(owner, "POST", accountsPath+"/connect", connectBody("mail-example", "demo", "unavailable@example.invalid", "Unavailable"), 400, &unavailable)
	if failure := unavailable.Error; failure.Status != apierror.FailedPrecondition || failure.Reason != "MAIL_PROVIDER_REQUEST_FAILED" ||
		failure.Metadata["code"] != "MAIL_EXAMPLE_ADDRESS_REQUIRED" || failure.Metadata["category"] != "configuration" || failure.Metadata["retryable"] != false {
		t.Fatalf("unexpected demo address failure: %+v", failure)
	}

	waitForJob := func(t *testing.T, id, want string, load func() job) job {
		t.Helper()
		deadline := time.NewTimer(30 * time.Second)
		defer deadline.Stop()
		tick := time.NewTicker(200 * time.Millisecond)
		defer tick.Stop()
		for {
			item := load()
			switch item.Status {
			case want:
				return item
			case "", "pending", "running", "submitting":
			default:
				t.Fatalf("mail job %s: got status %q, want %q, error %s", id, item.Status, want, item.Error)
			}
			select {
			case <-deadline.C:
				t.Fatalf("mail job %s: timed out waiting for %q, last status %q", id, want, item.Status)
			case <-ctx.Done():
				t.Fatalf("mail job %s: %v", id, ctx.Err())
			case <-tick.C:
			}
		}
	}
	listMessages := func(t *testing.T, actor pluginSession, accountID string, filter url.Values) []message {
		t.Helper()
		request := pluginRequests(t, &app)
		if filter == nil {
			filter = url.Values{}
		}
		filter.Set("accountId", accountID)
		var list mailPluginData[[]message]
		request(actor, "GET", "mail/messages?"+filter.Encode(), "", 200, &list)
		return list.Data
	}
	readMessage := func(t *testing.T, route string) message {
		t.Helper()
		request := pluginRequests(t, &app)
		var reply mailPluginData[message]
		request(owner, "GET", route, "", 200, &reply)
		return reply.Data
	}
	assertFlags := func(t *testing.T, msg message, read, starred bool) {
		t.Helper()
		if msg.Read == nil || *msg.Read != read || msg.Starred == nil || *msg.Starred != starred {
			t.Fatalf("message %s (%s): expected read=%t and starred=%t", msg.Subject, msg.ID, read, starred)
		}
	}
	const attachmentContent = "NocoBase Mail demo attachment\nSynthetic content for local testing only.\n"
	assertAttachment := func(t *testing.T, session pluginSession, route string) {
		t.Helper()
		const origin = "http://localhost:13000"
		r := httptest.NewRequest("GET", origin+"/main/api/"+route, nil).WithContext(ctx)
		r.Header.Set("Origin", origin)
		for _, cookie := range session {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		kind, params, err := mime.ParseMediaType(w.Header().Get("Content-Disposition"))
		if w.Code != 200 || err != nil || kind != "attachment" || params["filename"] != "project-brief.txt" || w.Header().Get("Content-Type") != "text/plain" || w.Body.String() != attachmentContent {
			t.Fatalf("GET %s: status %d, headers %v, body %q", route, w.Code, w.Header(), w.Body.String())
		}
	}

	const recipient = "mail-recipient@example.test"
	const sentText = "Delivery stays in the offline demo."
	type mailbox struct {
		accountID, syncID, messagePath, attachmentPath, sentPath, sentSubject, submissionID string
	}
	mailboxes := make(map[string]mailbox, len(profiles))
	for _, profile := range profiles {
		t.Run(profile.name, func(t *testing.T) {
			request := pluginRequests(t, &app)
			var connected mailPluginData[account]
			request(owner, "POST", accountsPath+"/connect", connectBody(profile.typ, profile.name, profile.address, profile.displayName), 201, &connected)
			a := connected.Data
			if a.ID == "" || a.Status != "active" || a.Address != profile.address || a.DisplayName != profile.displayName || a.Provider.Name != profile.name || a.Provider.Type != profile.typ {
				t.Fatalf("unexpected connected account: %+v", a)
			}

			personalPath := accountsPath + "/" + a.ID
			var started mailPluginData[job]
			request(owner, "POST", personalPath+"/sync", `{"mode":"initial"}`, 202, &started)
			if started.Data.ID == "" || started.Data.AccountID != a.ID || started.Data.Mode != "initial" {
				t.Fatalf("unexpected sync run: %+v", started.Data)
			}
			run := waitForJob(t, started.Data.ID, "completed", func() job {
				var reply mailPluginData[job]
				request(owner, "GET", "me/mail/syncRuns/"+started.Data.ID, "", 200, &reply)
				return reply.Data
			})
			if !run.HistoryComplete {
				t.Fatalf("sync run did not complete mailbox history: %+v", run)
			}
			if profile.name == profiles[0].name || profile.name == profiles[1].name {
				var reply mailPluginData[job]
				var active string
				if err := app.db.QueryRowContext(ctx, `INSERT INTO mail_sync_runs(id,account_id,requested_by,mode,phase,status,active_key,revision,policy,created_at,updated_at) SELECT gen_random_uuid(),account_id,requested_by,'incremental','preparing','pending',account_id::text,7,policy,now(),now() FROM mail_sync_runs WHERE id=? RETURNING id`, run.ID).Scan(&active); err != nil {
					t.Fatal(err)
				}
				request(owner, "POST", personalPath+"/sync", `{"mode":"incremental"}`, 202, &reply)
				if reply.Data.ID != active {
					t.Fatal("a second sync replaced an active run")
				}
				runPath := "mail/syncRuns/" + active
				retryStatus := 202
				if profile.name == profiles[1].name {
					runPath = "mail/settings/syncRuns/" + active
					retryStatus = 200
				}
				request(owner, "POST", runPath+"/cancel", "", 200, &reply)
				if reply.Data.ID != active || reply.Data.Status != "cancelled" {
					t.Fatal("sync cancellation failed")
				}
				request(owner, "POST", runPath+"/cancel", "", 400, nil)
				request(owner, "POST", runPath+"/retry", "", retryStatus, &reply)
				if reply.Data.ID == "" || reply.Data.ID == active || reply.Data.Mode != "incremental" {
					t.Fatal("sync retry did not create a new incremental run")
				}
				retryID := reply.Data.ID
				waitForJob(t, retryID, "completed", func() job {
					var current mailPluginData[job]
					request(owner, "GET", "me/mail/syncRuns/"+retryID, "", 200, &current)
					return current.Data
				})
				var retained bool
				if err := app.db.QueryRowContext(ctx, `SELECT status='cancelled' AND revision=8 AND active_key IS NULL FROM mail_sync_runs WHERE id=?`, active).Scan(&retained); err != nil || !retained {
					t.Fatalf("retry changed the old cancelled run: %v", err)
				}
			}

			var folders mailPluginData[[]struct{ ProviderFolderID, Type string }]
			request(owner, "GET", personalPath+"/folders", "", 200, &folders)
			byType := make(map[string]string, len(folders.Data))
			for _, folder := range folders.Data {
				byType[folder.Type] = folder.ProviderFolderID
			}
			if byType["inbox"] != "demo-inbox" || byType["sent"] != "demo-sent" {
				t.Fatalf("unexpected synced folders: %+v", folders.Data)
			}
			inbox := listMessages(t, owner, a.ID, url.Values{"folderId": {byType["inbox"]}})
			if len(inbox) != 4 {
				t.Fatalf("inbox: got %d messages, want 4", len(inbox))
			}
			var project message
			for _, item := range inbox {
				if item.ProviderMessageID == "demo-project-update" {
					project = item
					break
				}
			}
			if project.ID == "" || project.AccountID != a.ID || !project.HasAttachments {
				t.Fatalf("missing fixture message with attachment: %+v", project)
			}

			filter := url.Values{"folderId": {byType["inbox"]}, "accountId": {a.ID}}
			var count mailPluginData[int]
			request(owner, "GET", "mail/messages/count?"+filter.Encode()+"&participant=alex%40example.test&starred=true&q=Project", "", 200, &count)
			if count.Data != 1 {
				t.Fatalf("combined message count = %d", count.Data)
			}
			request(owner, "GET", "mail/messages/count?"+filter.Encode()+"&unread=true", "", 200, &count)
			if count.Data != 2 {
				t.Fatalf("unread inbox count = %d", count.Data)
			}
			request(owner, "GET", "mail/messages/countUnread", "", 200, &count)
			if count.Data < 2 {
				t.Fatal("unread messages missing from the workspace")
			}
			type pageMeta struct {
				NextPageToken string
				Total         *int
			}
			filter.Set("pageSize", "2")
			for _, path := range []string{"mail/messages", "mail/conversations"} {
				endpoint := path + "?" + filter.Encode()
				for index := 0; index < 2; index++ {
					var page struct {
						Data []struct {
							ID       string
							Message  message
							Messages []message
						}
						Meta pageMeta
					}
					request(owner, "GET", endpoint, "", 200, &page)
					if len(page.Data) != 2 || (index == 0) != (page.Meta.NextPageToken != "") || (index == 0) != (page.Meta.Total != nil) || page.Meta.Total != nil && *page.Meta.Total != len(inbox) {
						t.Fatalf("%s page %d has inconsistent pagination", path, index)
					}
					for i, row := range page.Data {
						id := row.ID
						if path == "mail/conversations" {
							id = row.Message.ID
							if len(row.Messages) != 1 || row.Messages[0].ID != id {
								t.Fatal("unexpected conversation members")
							}
						}
						if id != inbox[2*index+i].ID {
							t.Fatalf("%s cursor repeated or skipped a message", path)
						}
					}
					endpoint += "&pageToken=" + url.QueryEscape(page.Meta.NextPageToken)
				}
				var invalid apierror.Body
				request(owner, "GET", path+"?"+filter.Encode()+"&pageToken=invalid", "", 400, &invalid)
				if invalid.Error.Reason != "INVALID_MAIL_REQUEST" {
					t.Fatal("wrong cursor refusal")
				}
			}
			var conversation mailPluginData[[]message]
			thread := "mail/accounts/" + a.ID + "/conversations/demo-conversation-project/messages"
			request(owner, "GET", thread, "", 200, &conversation)
			if len(conversation.Data) != 1 || conversation.Data[0].ID != project.ID {
				t.Fatal("wrong conversation detail")
			}
			request(peer, "GET", thread, "", 404, nil)
			request(peer, "GET", "mail/messages/countUnread", "", 200, &count)
			if count.Data != 0 {
				t.Fatal("unread count crossed mailbox owners")
			}

			messagePath := "mail/accounts/" + a.ID + "/messages/" + project.ID
			retryPath := messagePath + "/retryContent"
			request(peer, "POST", retryPath, "", 404, nil)
			var existing mailPluginData[message]
			request(owner, "POST", retryPath, "", 200, &existing)
			if existing.Data.ID != project.ID || existing.Data.Text != "Here is the project update. The attached brief is a synthetic text file." {
				t.Fatal("retry changed complete message")
			}
			if _, err := app.db.ExecContext(ctx, `UPDATE mail_messages SET content_status='deferred' WHERE id=?`, project.ID); err != nil {
				t.Fatal(err)
			}
			var unsupported apierror.Body
			request(owner, "POST", retryPath, "", 400, &unsupported)
			if unsupported.Error.Reason != "MAIL_PROVIDER_OPERATION_UNSUPPORTED" {
				t.Fatalf("unexpected retry refusal %q", unsupported.Error.Reason)
			}
			var unchanged string
			if err := app.db.QueryRowContext(ctx, `UPDATE mail_messages SET content_status='complete' WHERE id=? AND content_status='deferred' RETURNING text`, project.ID).Scan(&unchanged); err != nil || unchanged != existing.Data.Text {
				t.Fatal("unsupported retry mutated the message", err)
			}
			if profile.name == profiles[0].name {
				var label mailPluginData[struct{ ID string }]
				request(peer, "POST", "me/mail/labels", `{"name":"Peer private","color":"blue"}`, 201, &label)
				if label.Data.ID == "" {
					t.Fatal("missing peer label")
				}
				payload := fmt.Sprintf(`{"addLabelIds":[%q]}`, label.Data.ID)
				var problem apierror.Body
				request(owner, "POST", messagePath+"/modifyLabels", payload, 400, &problem)
				if problem.Error.Reason != "MAIL_LABEL_NOT_FOUND" {
					t.Fatal("unexpected foreign label error")
				}
				request(peer, "POST", messagePath+"/modifyLabels", payload, 404, nil)
			}
			project = readMessage(t, messagePath)
			if project.Subject != "Project update and brief" || project.Text != "Here is the project update. The attached brief is a synthetic text file." || project.From.Address != "alex@example.test" || len(project.To) != 1 || project.To[0].Address != a.Address || len(project.Attachments) != 1 {
				t.Fatalf("unexpected fixture message: %+v", project)
			}
			assertFlags(t, project, true, true)
			attachment := project.Attachments[0]
			if attachment.ID == "" || attachment.ProviderAttachmentID != "demo-project-brief" || attachment.FileName != "project-brief.txt" || attachment.ContentType != "text/plain" || attachment.Size != len(attachmentContent) {
				t.Fatalf("unexpected attachment metadata: %+v", attachment)
			}
			attachmentPath := messagePath + "/attachments/" + url.PathEscape(attachment.ID)
			assertAttachment(t, owner, attachmentPath)

			var patched mailPluginData[message]
			request(owner, "PATCH", messagePath, `{"read":false,"starred":false}`, 200, &patched)
			assertFlags(t, patched.Data, false, false)
			assertFlags(t, readMessage(t, messagePath), false, false)

			var identities mailPluginData[[]struct {
				ID, Address        string
				IsPrimary, CanSend bool
			}]
			request(owner, "GET", personalPath+"/identities", "", 200, &identities)
			if len(identities.Data) != 1 || identities.Data[0].ID == "" || identities.Data[0].Address != a.Address || !identities.Data[0].IsPrimary || !identities.Data[0].CanSend {
				t.Fatalf("unexpected sending identities: %+v", identities.Data)
			}
			credentialState := func() (string, int) {
				t.Helper()
				var ref string
				var runs int
				if err := app.db.QueryRowContext(ctx, "SELECT credential_reference,(SELECT count(*) FROM mail_sync_runs WHERE account_id=a.id) FROM mail_accounts a WHERE id=?", a.ID).Scan(&ref, &runs); err != nil {
					t.Fatal(err)
				}
				return ref, runs
			}
			oldRef, runs := credentialState()
			reconnect := connectBody(profile.typ, profile.name, profile.address, profile.displayName)
			if profile.name == "demo" {
				request(peer, "POST", accountsPath+"/connect", reconnect, 500, nil)
				if _, err := app.db.ExecContext(ctx, "ALTER TABLE mail_identities ADD CONSTRAINT reject_mail_reconnect CHECK(display_name<>'Reject reconnect') NOT VALID"); err != nil {
					t.Fatal(err)
				}
				request(owner, "POST", accountsPath+"/connect", connectBody(profile.typ, profile.name, profile.address, "Reject reconnect"), 500, nil)
				if _, err := app.db.ExecContext(ctx, "ALTER TABLE mail_identities DROP CONSTRAINT reject_mail_reconnect"); err != nil {
					t.Fatal(err)
				}
				if ref, count := credentialState(); ref != oldRef || count != runs {
					t.Fatal("rejected reconnect altered credentials or sync jobs")
				}
			}
			request(owner, "POST", accountsPath+"/connect", reconnect, 201, &connected)
			if ref, count := credentialState(); ref == oldRef || count != runs || connected.Data.ID != a.ID {
				t.Fatal("reconnect did not rotate credentials in place")
			}
			var clean bool
			if err := app.db.QueryRowContext(ctx, "SELECT NOT EXISTS(SELECT 1 FROM mail_credentials c WHERE c.purpose='account' AND NOT EXISTS(SELECT 1 FROM mail_accounts a WHERE a.credential_reference=c.reference)) AND EXISTS(SELECT 1 FROM mail_identities WHERE account_id=? AND id=? AND primary_for_account_id=?)", a.ID, identities.Data[0].ID, a.ID).Scan(&clean); err != nil || !clean {
				t.Fatal("reconnect leaked credentials or changed the primary identity", err)
			}
			subject := "Offline acceptance delivery for " + profile.name
			var submitted mailPluginData[job]
			const sendEndpoint = "mail/messages/send"
			composeNow := fmt.Sprintf(`{"accountId":%q,"identityId":%q,"to":[{"address":%q}],"subject":%q,"text":%q,"idempotencyKey":"mail-plugin-acceptance"}`, a.ID, identities.Data[0].ID, recipient, subject, sentText)
			request(peer, "POST", sendEndpoint, composeNow, 403, nil)
			request(owner, "POST", sendEndpoint, composeNow, 200, &submitted)
			if submitted.Data.ID == "" || submitted.Data.Status != "accepted" || submitted.Data.AccountID != a.ID || submitted.Data.ProviderMessageID != "demo-sent-001" {
				t.Fatalf("unexpected immediate delivery status %q", submitted.Data.Status)
			}
			var replay mailPluginData[job]
			request(owner, "POST", sendEndpoint, composeNow, 200, &replay)
			if replay.Data.ID != submitted.Data.ID || replay.Data.ProviderMessageID != submitted.Data.ProviderMessageID || replay.Data.Status != "accepted" {
				t.Fatal("immediate replay lost provider receipt")
			}
			request(owner, "POST", sendEndpoint, strings.Replace(composeNow, sentText, "Changed", 1), 409, nil)
			var refresh int
			if err := app.db.QueryRowContext(ctx, "SELECT count(*) FROM mail_outbox WHERE aggregate_id=? AND type='requestMailboxSync'", submitted.Data.ID).Scan(&refresh); err != nil || refresh != 3 {
				t.Fatal("missing or duplicate refresh requests", refresh, err)
			}
			delivered := waitForJob(t, submitted.Data.ID, "accepted", func() job {
				var log mailPluginData[[]job]
				request(owner, "GET", "mail/submissions", "", 200, &log)
				for _, item := range log.Data {
					if item.ID == submitted.Data.ID {
						return item
					}
				}
				return job{}
			})
			if delivered.AccountID != a.ID || delivered.ProviderMessageID != "demo-sent-001" || delivered.Subject != subject || len(delivered.Error) != 0 {
				t.Fatalf("unexpected accepted demo delivery: %+v", delivered)
			}
			sentFolder := listMessages(t, owner, a.ID, url.Values{"folderId": {byType["sent"]}})
			var sent message
			for _, item := range sentFolder {
				if item.ProviderMessageID == delivered.ProviderMessageID {
					sent = item
					break
				}
			}
			if sent.ID == "" || sent.Subject != subject || sent.InternetMessageID != "<demo-sent-001@example.test>" {
				t.Fatalf("accepted demo delivery missing from Sent: %+v", sentFolder)
			}
			sentPath := "mail/accounts/" + a.ID + "/messages/" + sent.ID
			sent = readMessage(t, sentPath)
			if sent.Text != sentText || sent.From.Address != a.Address || len(sent.To) != 1 || sent.To[0].Address != recipient {
				t.Fatalf("unexpected persisted Sent message: %+v", sent)
			}
			mailboxes[profile.name] = mailbox{a.ID, run.ID, messagePath, attachmentPath, sentPath, subject, delivered.ID}
		})
	}
	if len(mailboxes) != len(profiles) {
		t.Fatalf("exercised %d of %d demo mailboxes before restart", len(mailboxes), len(profiles))
	}

	assertIsolation := func() {
		t.Helper()
		var accounts mailPluginData[[]account]
		request(peer, "GET", accountsPath, "", 200, &accounts)
		if len(accounts.Data) != 0 {
			t.Fatalf("peer saw owner accounts: %+v", accounts.Data)
		}
		for _, profile := range profiles {
			box := mailboxes[profile.name]
			if list := listMessages(t, peer, box.accountID, nil); len(list) != 0 {
				t.Fatalf("peer saw %s messages: %+v", profile.name, list)
			}
			for _, route := range []string{box.messagePath, box.attachmentPath, box.sentPath, accountsPath + "/" + box.accountID + "/folders", "me/mail/syncRuns/" + box.syncID} {
				var problem apierror.Body
				request(peer, "GET", route, "", 404, &problem)
				want := "MAIL_ACCOUNT_NOT_FOUND"
				switch route {
				case box.messagePath, box.sentPath:
					want = "MAIL_MESSAGE_NOT_FOUND"
				case "me/mail/syncRuns/"+box.syncID:
					want = "MAIL_SYNC_RUN_NOT_FOUND"
				}
				if problem.Error.Reason != want {
					t.Fatalf("peer GET %s: got %s, want %s",route,problem.Error.Reason,want)
				}
			}
			request(peer, "PATCH", box.messagePath, `{"read":true,"starred":true}`, 404, nil)
		}
		var log mailPluginData[[]job]
		request(peer, "GET", "mail/submissions", "", 200, &log)
		if len(log.Data) != 0 {
			t.Fatalf("peer saw owner submissions: %+v", log.Data)
		}
		request(peer, "GET", "mail/settings/accounts", "", 403, nil)
	}
	assertIsolation()

	err = app.Close()
	app = nil
	if err != nil {
		t.Fatal(err)
	}
	app, err = Start(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	owner = signIn("testroot", password)
	peer = signIn("mailpeer", peerPassword)
	assertProviders()
	assertIsolation()

	var accounts mailPluginData[[]account]
	request(owner, "GET", accountsPath, "", 200, &accounts)
	if len(accounts.Data) != len(profiles) {
		t.Fatalf("after restart: got %d accounts, want %d", len(accounts.Data), len(profiles))
	}
	var log mailPluginData[[]job]
	request(owner, "GET", "mail/submissions", "", 200, &log)
	if len(log.Data) != len(profiles) {
		t.Fatalf("after restart: got %d deliveries, want %d", len(log.Data), len(profiles))
	}
	for _, profile := range profiles {
		box := mailboxes[profile.name]
		var persisted account
		for _, item := range accounts.Data {
			if item.ID == box.accountID {
				persisted = item
				break
			}
		}
		if persisted.Address != profile.address || persisted.Provider.Type != profile.typ || persisted.Status != "active" {
			t.Fatalf("after restart: unexpected %s account %+v", profile.name, persisted)
		}
		assertFlags(t, readMessage(t, box.messagePath), false, false)
		assertAttachment(t, owner, box.attachmentPath)
		if sent := readMessage(t, box.sentPath); sent.Subject != box.sentSubject || sent.Text != sentText {
			t.Fatalf("after restart: unexpected %s Sent message %+v", profile.name, sent)
		}
		var delivered job
		for _, item := range log.Data {
			if item.ID == box.submissionID {
				delivered = item
				break
			}
		}
		if delivered.Status != "accepted" || delivered.AccountID != box.accountID || delivered.ProviderMessageID != "demo-sent-001" {
			t.Fatalf("after restart: unexpected %s delivery %+v", profile.name, delivered)
		}
	}

	type logPage struct {
		Data []struct {
			ID, AccountID, Status, BatchID string
			Recipients                     []address
			CanCancel, Bulk                bool
		}
		Meta struct{ Page, PageSize, Total int }
	}
	readLog := func(session pluginSession, path string) logPage {
		t.Helper()
		var page logPage
		request(session, "GET", path, "", 200, &page)
		return page
	}
	for _, path := range []string{"mail/syncRuns", "mail/submissions"} {
		first := readLog(owner, path+"?pageSize=1&page=1")
		second := readLog(owner, path+"?pageSize=1&page=2")
		if first.Meta.Total < len(profiles) || first.Meta.Total != second.Meta.Total || first.Meta.PageSize != 1 || second.Meta.Page != 2 || len(first.Data) != 1 || len(second.Data) != 1 || first.Data[0].ID == "" || first.Data[0].ID == second.Data[0].ID {
			t.Fatalf("%s: inconsistent log pages", path)
		}
		if page := readLog(peer, path); page.Meta.Total != 0 || len(page.Data) != 0 {
			t.Fatalf("%s: peer read another user's log", path)
		}
		request(owner, "GET", path+"?page=0", "", 400, nil)
	}
	box := mailboxes[profiles[0].name]
	const attachmentURL = "http://localhost:13000/main/api/mail/attachments"
	var multipartBody bytes.Buffer
	writer := multipart.NewWriter(&multipartBody)
	part, err := writer.CreateFormFile("file", "测试-file.bin")
	if err != nil {
		t.Fatal(err)
	}
	chunk := bytes.Repeat([]byte{0, 1, 0xfe, 0xff}, 1<<18)
	for i := 0; i < 17; i++ {
		if _, err := part.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	upload := httptest.NewRequest("POST", attachmentURL, &multipartBody).WithContext(ctx)
	upload.Header.Set("Origin", "http://localhost:13000")
	upload.Header.Set("Content-Type", writer.FormDataContentType())
	for _, cookie := range owner {
		upload.AddCookie(cookie)
	}
	written := httptest.NewRecorder()
	app.ServeHTTP(written, upload)
	var fileReply mailPluginData[struct {
		ID   string
		Size int
	}]
	if written.Code != 201 || json.Unmarshal(written.Body.Bytes(), &fileReply) != nil || fileReply.Data.ID == "" || fileReply.Data.Size != 17<<20 {
		t.Fatalf("mail upload returned %d", written.Code)
	}
	filePath := "mail/attachments/" + fileReply.Data.ID
	request(peer, "GET", filePath, "", 404, nil)
	request(owner, "GET", "mail/attachments/00000000-0000-4000-a000-000000000000", "", 404, nil)
	get := httptest.NewRequest("GET", attachmentURL+"/"+fileReply.Data.ID, nil).WithContext(ctx)
	get.Header.Set("Origin", "http://localhost:13000")
	for _, cookie := range owner {
		get.AddCookie(cookie)
	}
	downloaded := httptest.NewRecorder()
	app.ServeHTTP(downloaded, get)
	disposition, params, err := mime.ParseMediaType(downloaded.Header().Get("Content-Disposition"))
	if downloaded.Code != 200 || downloaded.Body.Len() != 17<<20 || err != nil || disposition != "attachment" || params["filename"] != "测试-file.bin" || downloaded.Header().Get("Cache-Control") != "private, no-store" || downloaded.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("invalid outbound mail download, status %d size %d", downloaded.Code, downloaded.Body.Len())
	}
	for i := 0; i < 17; i++ {
		if !bytes.Equal(downloaded.Body.Next(len(chunk)), chunk) {
			t.Fatalf("wrong bytes at MiB %d", i)
		}
	}
	postUpload := func(body io.Reader, media string, want int, reason string) {
		t.Helper()
		req := httptest.NewRequest("POST", attachmentURL, body).WithContext(ctx)
		req.Header.Set("Origin", "http://localhost:13000")
		req.Header.Set("Content-Type", media)
		for _, cookie := range owner {
			req.AddCookie(cookie)
		}
		res := httptest.NewRecorder()
		app.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("attachment upload: got %d want %d", res.Code, want)
		}
		if reason != "" {
			var problem struct{ Error struct{ Reason string } }
			if json.Unmarshal(res.Body.Bytes(), &problem) != nil || problem.Error.Reason != reason {
				t.Fatalf("attachment upload: unexpected reason %q", problem.Error.Reason)
			}
		}
	}
	postUpload(bytes.NewReader(nil), "application/json", 415, "INVALID_MAIL_REQUEST")
	postUpload(bytes.NewReader([]byte("bad")), "multipart/form-data; boundary=none", 400, "INVALID_MAIL_REQUEST")
	uploadPart := func(size int, want int, reason string) {
		t.Helper()
		var start, end bytes.Buffer
		form := multipart.NewWriter(&start)
		if _, err := form.CreateFormFile("file", "boundary.bin"); err != nil {
			t.Fatal(err)
		}
		prefix := start.Len()
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		end.Write(start.Bytes()[prefix:])
		start.Truncate(prefix)
		parts := []io.Reader{&start}
		for size > 0 {
			n := min(len(chunk), size)
			parts = append(parts, bytes.NewReader(chunk[:n]))
			size -= n
		}
		parts = append(parts, &end)
		postUpload(io.MultiReader(parts...), form.FormDataContentType(), want, reason)
	}
	uploadPart(25<<20, 201, "")
	uploadPart((25<<20)+1, 400, "INVALID_MAIL_REQUEST")
	uploadPart(27<<20, 413, "BODY_TOO_LARGE")
	var emptyForm bytes.Buffer
	missing := multipart.NewWriter(&emptyForm)
	if err := missing.WriteField("file", "not a file"); err != nil {
		t.Fatal(err)
	}
	if err := missing.Close(); err != nil {
		t.Fatal(err)
	}
	postUpload(&emptyForm, missing.FormDataContentType(), 400, "INVALID_MAIL_REQUEST")
	attachmentCount := func() int {
		t.Helper()
		count := 0
		err := filepath.WalkDir(cfg.Paths.Storage, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !entry.IsDir() && filepath.Base(filepath.Dir(path)) == "outbound" {
				count++
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return count
	}
	if count := attachmentCount(); count != 2 {
		t.Fatalf("unexpected number of files after upload boundaries: %d", count)
	}
	if _, err := app.db.ExecContext(ctx, `ALTER TABLE mail_outbound_attachments ADD CONSTRAINT reject_mail_upload CHECK(size<>321) NOT VALID`); err != nil {
		t.Fatal(err)
	}
	uploadPart(321, 500, "")
	if _, err := app.db.ExecContext(ctx, `ALTER TABLE mail_outbound_attachments DROP CONSTRAINT reject_mail_upload`); err != nil {
		t.Fatal(err)
	}
	var storedFiles int
	if err := app.db.QueryRowContext(ctx, `SELECT count(*) FROM mail_outbound_attachments WHERE expires_at::timestamptz-created_at::timestamptz=interval '24 hours'`).Scan(&storedFiles); err != nil || storedFiles != 2 || attachmentCount() != 2 {
		t.Fatal("failed upload left an attachment or changed expiry", err)
	}

	var identities mailPluginData[[]struct{ ID string }]
	request(owner, "GET", accountsPath+"/"+box.accountID+"/identities", "", 200, &identities)
	if len(identities.Data) != 1 {
		t.Fatal("missing offline sending identity")
	}
	body := fmt.Sprintf(`{"accountId":%q,"identityId":%q,"recipients":[{"address":"first@example.test"},{"address":"second@example.test"}],"subject":"Offline batch","text":"Scheduled offline","scheduledAt":%q,"idempotencyKey":"offline-batch"}`, box.accountID, identities.Data[0].ID, time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano))
	const bulkPath = "mail/messages/sendBulk"
	request(peer, "POST", bulkPath, body, 403, nil)
	for _, stmt := range []string{`CREATE FUNCTION reject_second_send() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.type='sendScheduledMail' AND EXISTS(SELECT 1 FROM mail_submissions WHERE id::text=NEW.aggregate_id::text AND idempotency_key LIKE 'bulk:%:1') THEN RAISE EXCEPTION 'injected queue failure'; END IF; RETURN NEW; END $$`, `CREATE TRIGGER reject_second BEFORE INSERT ON mail_outbox FOR EACH ROW EXECUTE FUNCTION reject_second_send()`} {
		if _, err := app.db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	request(owner, "POST", bulkPath, body, 500, nil)
	if _, err := app.db.ExecContext(ctx, "DROP TRIGGER reject_second ON mail_outbox"); err != nil {
		t.Fatal(err)
	}
	checkBatch := func(want int) {
		t.Helper()
		var jobs, events int
		if err := app.db.QueryRowContext(ctx, `SELECT count(DISTINCT s.id),count(o.id) FROM mail_submissions s LEFT JOIN mail_outbox o ON o.aggregate_id::text=s.id::text WHERE s.account_id=? AND s.idempotency_key LIKE 'bulk:%'`, box.accountID).Scan(&jobs, &events); err != nil || jobs != want || events != want {
			t.Fatalf("bulk submission counts %d/%d want %d: %v", jobs, events, want, err)
		}
	}
	checkBatch(1)
	request(owner, "POST", bulkPath, body, 200, nil)
	request(owner, "POST", bulkPath, body, 200, nil)
	request(owner, "POST", bulkPath, strings.Replace(body, "Scheduled offline", "Edited offline", 1), 409, nil)
	checkBatch(2)
	grouped := readLog(owner, "mail/submissions?bulkOnly=true&groupByBatch=true&pageSize=1")
	if grouped.Meta.Total != 1 || len(grouped.Data) != 2 || grouped.Data[0].BatchID == "" || grouped.Data[0].BatchID != grouped.Data[1].BatchID || grouped.Data[0].ID == grouped.Data[1].ID {
		t.Fatal("bulk page split a batch or counted recipients as entries")
	}
	for _, item := range grouped.Data {
		if !item.Bulk || !item.CanCancel || item.Status != "pending" || len(item.Recipients) != 1 || item.AccountID != box.accountID {
			t.Fatal("unexpected scheduled submission projection")
		}
	}
	if page := readLog(owner, "mail/submissions?bulkOnly=true&pageSize=1"); page.Meta.Total != 2 || len(page.Data) != 1 {
		t.Fatal("ungrouped log omitted a recipient")
	}
	if page := readLog(owner, "mail/submissions?groupByBatch=true"); page.Meta.Total != len(profiles)+1 || len(page.Data) != len(profiles)+2 {
		t.Fatal("mixed log lost a single submission or a batch recipient")
	}
	if page := readLog(peer, "mail/submissions?bulkOnly=true&groupByBatch=true"); page.Meta.Total != 0 || len(page.Data) != 0 {
		t.Fatal("peer saw bulk log")
	}
	first := grouped.Data[0].ID
	second := grouped.Data[1].ID
	const settingsPath = "mail/settings/"
	for _, route := range []string{"overview", "accounts", "syncRuns", "submissions"} {
		request(peer, "GET", settingsPath+route, "", 403, nil)
	}
	grantMailAdmin := func(action string) {
		t.Helper()
		key := "mail-admin-" + action
		request(owner, "POST", permissionSets, fmt.Sprintf(`{"key":%q,"title":%q,"grants":[{"resource":{"type":"resource","id":"mail.admin"},"actions":[{"action":%q}]}]}`, key, key, action), 201, nil)
		request(owner, "POST", permissionSets+"/"+key+"/assignments", fmt.Sprintf(`{"subject":{"type":"user","id":%q}}`, peerReply.User.ID), 201, nil)
	}
	grantMailAdmin("read")
	{
		type mailOverview struct {
			Configuration struct {
				Revision                string
				StoreEnabled, CanManage bool
			}
			Accounts  struct{ Total int }
			Providers []struct {
				Name, Title                  string
				AccountCount                 int
				Editable, Deletable, Enabled bool
				Settings                     struct{ Secrets map[string]bool }
			}
			Runtime struct {
				SyncBatchSize struct {
					Value  int
					Source string
				}
				PushWebhookSecretConfigured struct{ Value bool }
			}
		}
		secretValue := rand.Text() + rand.Text()
		readOverview := func(session pluginSession, canManage bool) mailOverview {
			t.Helper()
			var raw json.RawMessage
			request(session, "GET", settingsPath+"overview", "", 200, &raw)
			var view mailPluginData[mailOverview]
			if json.Unmarshal(raw, &view) != nil || bytes.Contains(raw, []byte(secretValue)) || view.Data.Configuration.CanManage != canManage || !view.Data.Configuration.StoreEnabled || view.Data.Configuration.Revision == "" || view.Data.Accounts.Total != len(mailboxes) {
				t.Fatal("invalid Mail configuration metadata, authorization or account totals")
			}
			return view.Data
		}
		peerView := readOverview(peer, false)
		for _, profile := range profiles {
			found := false
			for _, entry := range peerView.Providers {
				if entry.Name == profile.name {
					found = entry.AccountCount == 1 && !entry.Deletable
				}
			}
			if !found {
				t.Fatal("missing deployed mail provider account count")
			}
		}
		rev := readOverview(owner, true).Configuration.Revision
		const providersRoute = settingsPath + "providers"
		const runtimeRoute = settingsPath + "runtime"
		const managedRoute = providersRoute + "/localOnly"
		request(owner, "DELETE", providersRoute+"/demo?revision="+url.QueryEscape(rev), "", 400, nil)
		request(owner, "PATCH", runtimeRoute, fmt.Sprintf(`{"revision":%q,"syncBatchSize":0}`, rev), 400, nil)
		var saved json.RawMessage
		request(owner, "POST", providersRoute, fmt.Sprintf(`{"revision":%q,"name":"localOnly","type":"gmail","title":"Local fixture","enabled":false,"clientId":"local","clientSecret":%q}`, rev, secretValue), 201, &saved)
		if bytes.Contains(saved, []byte(secretValue)) {
			t.Fatal("provider secret exposed")
		}
		current := readOverview(owner, true)
		updated := current.Configuration.Revision
		if updated == rev {
			t.Fatal("provider write did not change revision")
		}
		var foundStored bool
		for _, entry := range current.Providers {
			if entry.Name == "localOnly" {
				foundStored = entry.Editable && entry.Deletable && !entry.Enabled && entry.Settings.Secrets["clientSecret"]
			}
		}
		if !foundStored {
			t.Fatal("missing private, disabled runtime provider")
		}
		var conflict apierror.Body
		request(owner, "PATCH", managedRoute, fmt.Sprintf(`{"revision":%q,"enabled":false}`, rev), 409, &conflict)
		if conflict.Error.Reason != "CONFIG_REVISION_CONFLICT" {
			t.Fatal("wrong stale revision error", conflict.Error.Reason)
		}
		request(owner, "PATCH", managedRoute, fmt.Sprintf(`{"revision":%q,"title":"Local changed","clientSecret":"[redacted]"}`, updated), 200, nil)
		checkSecret := func(path string) {
			t.Helper()
			var sealed string
			if err := app.db.QueryRowContext(ctx, "SELECT sealed_value FROM config_entries WHERE path=? AND value IS NULL", path).Scan(&sealed); err != nil || sealed == "" || bytes.Contains([]byte(sealed), []byte(secretValue)) {
				t.Fatal("missing sealed mail setting", err)
			}
		}
		checkSecret("mail.providers.localOnly.clientSecret")
		const grantRoute = "me/mail/authorizations"
		const authInput = `{"name":"localOnly","type":"gmail","initialSyncReceivedAfter":"2026-01-01T08:00:00+08:00","syncFolderIds":[]}`
		request(owner, "POST", grantRoute, authInput, 400, nil)
		request(owner, "PATCH", managedRoute, fmt.Sprintf(`{"revision":%q,"enabled":true}`, readOverview(owner, true).Configuration.Revision), 200, nil)
		request(owner, "POST", grantRoute, `{"name":"localOnly","type":"gmail","initialSyncReceivedAfter":"2026-01-01T00:00:00Z","scopes":["invalid"]}`, 400, nil)
		if _, err := app.db.ExecContext(ctx, "ALTER TABLE mail_authorization_states ADD CONSTRAINT reject_state CHECK(provider_name<>'localOnly') NOT VALID"); err != nil {
			t.Fatal(err)
		}
		request(owner, "POST", grantRoute, authInput, 500, nil)
		if _, err := app.db.ExecContext(ctx, "ALTER TABLE mail_authorization_states DROP CONSTRAINT reject_state"); err != nil {
			t.Fatal(err)
		}
		var orphan bool
		if err := app.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM mail_credentials WHERE purpose='authorization') OR EXISTS(SELECT 1 FROM mail_authorization_states)").Scan(&orphan); err != nil || orphan {
			t.Fatal("failed consent retained a state or a verifier", err)
		}
		const origin = "http://localhost:13000"
		req := httptest.NewRequest("POST", origin+"/main/api/"+grantRoute, strings.NewReader(authInput)).WithContext(ctx)
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/json")
		for _, c := range owner {
			req.AddCookie(c)
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, req)
		var grant mailPluginData[struct{ State, AuthorizationURL, ExpiresAt string }]
		if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &grant) != nil || grant.Data.State == "" || bytes.Contains(w.Body.Bytes(), []byte(secretValue)) {
			t.Fatal("invalid mail grant response", w.Code)
		}
		digest := func(v string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(v))) }
		h := digest(grant.Data.State)
		var binding *http.Cookie
		for _, c := range w.Result().Cookies() {
			if c.Name == "nb_mail_oauth_"+h[:16] {
				binding = c
			}
		}
		if binding == nil || binding.Path != "/main/mail/oauth/callback" || binding.MaxAge != 600 || binding.Secure || !binding.HttpOnly || binding.SameSite != http.SameSiteLaxMode {
			t.Fatal("invalid mail binding cookie")
		}
		var sealed, reference, storedBinding string
		if err := app.db.QueryRowContext(ctx, "SELECT c.value,c.reference,s.browser_binding_hash FROM mail_authorization_states s JOIN mail_credentials c ON c.reference=s.verifier_credential_reference WHERE s.state_hash=? AND s.consumed_at IS NULL AND s.sync_folder_ids::text='[]' AND s.expires_at>now() AND s.initial_sync_received_after='2026-01-01T00:00:00Z'", h).Scan(&sealed, &reference, &storedBinding); err != nil || storedBinding != digest(binding.Value) {
			t.Fatal("lost mail binding or folder selection", err)
		}
		keys, err := secrets.New(cfg.SecretKeys, "@nocobase/app-plugin-mail/credentials")
		if err != nil {
			t.Fatal(err)
		}
		plain, err := keys.Open(sealed, reference, "authorization")
		var v struct{ CodeVerifier string }
		if err != nil || json.Unmarshal([]byte(plain), &v) != nil || len(v.CodeVerifier) != 86 || strings.Contains(w.Body.String(), v.CodeVerifier) {
			t.Fatal("invalid protected verifier")
		}
		challenge := sha256.Sum256([]byte(v.CodeVerifier))
		u, err := url.Parse(grant.Data.AuthorizationURL)
		if err != nil || u.Host != "accounts.google.com" || u.Query().Get("code_challenge") != base64.RawURLEncoding.EncodeToString(challenge[:]) || u.Query().Get("state") != grant.Data.State || u.Query().Get("redirect_uri") != origin+binding.Path {
			t.Fatal("invalid Gmail URL or PKCE")
		}
		for _, valid := range []bool{false, true, true} {
			cb := httptest.NewRequest("GET", origin+binding.Path+"?error=access_denied&state="+url.QueryEscape(grant.Data.State), nil).WithContext(ctx)
			c := *binding
			if !valid {
				c.Value = rand.Text()
			}
			cb.AddCookie(&c)
			denied := httptest.NewRecorder()
			app.ServeHTTP(denied, cb)
			var consumed, missing bool
			if err := app.db.QueryRowContext(ctx, "SELECT consumed_at IS NOT NULL,NOT EXISTS(SELECT 1 FROM mail_credentials WHERE reference=?) FROM mail_authorization_states WHERE state_hash=?", reference, h).Scan(&consumed, &missing); err != nil || consumed != valid || missing != valid || denied.Code != 302 {
				t.Fatal("wrong OAuth denial consumption", err, denied.Code)
			}
		}
		updated = readOverview(owner, true).Configuration.Revision
		request(owner, "PATCH", runtimeRoute, fmt.Sprintf(`{"revision":%q,"syncBatchSize":23,"pushWebhookSecret":%q}`, updated, secretValue), 200, &saved)
		if bytes.Contains(saved, []byte(secretValue)) {
			t.Fatal("webhook secret exposed")
		}
		checkSecret("mail.pushWebhookSecret")
		current = readOverview(owner, true)
		if current.Runtime.SyncBatchSize.Value != 23 || current.Runtime.SyncBatchSize.Source != "store" || !current.Runtime.PushWebhookSecretConfigured.Value {
			t.Fatal("runtime settings were not effective")
		}
		request(owner, "PATCH", runtimeRoute, fmt.Sprintf(`{"revision":%q,"syncBatchSize":null}`, current.Configuration.Revision), 200, nil)
		current = readOverview(owner, true)
		if current.Runtime.SyncBatchSize.Value != peerView.Runtime.SyncBatchSize.Value || current.Runtime.SyncBatchSize.Source == "store" {
			t.Fatal("runtime reset did not restore deployment")
		}
		request(owner, "DELETE", managedRoute+"?revision="+url.QueryEscape(current.Configuration.Revision), "", 204, nil)
		var residual int
		if err := app.db.QueryRowContext(ctx, "SELECT count(*) FROM config_entries WHERE path LIKE 'mail.providers.localOnly.%'").Scan(&residual); err != nil || residual != 0 {
			t.Fatal("deleting provider left stored entries", err)
		}
	}
	var accountPage struct {
		Data []struct {
			ID, OwnerName, UserID, LastSyncedAt string
			Scopes, SyncFolderIDs               json.RawMessage
		}
		Meta struct{ Total int }
	}
	request(peer, "GET", settingsPath+"accounts?q=testroot&pageSize=1", "", 200, &accountPage)
	if len(accountPage.Data) != 1 || accountPage.Meta.Total != len(profiles) {
		t.Fatal("mail settings account owner query failed")
	}
	listed := accountPage.Data[0]
	if listed.OwnerName != "testroot" || listed.UserID == "" || listed.LastSyncedAt == "" || listed.Scopes != nil || listed.SyncFolderIDs != nil {
		t.Fatal("mail settings account fields invalid")
	}
	type adminEntry struct {
		Error struct {
			Code string
			Recipients json.RawMessage
		}
		ID, AccountID                                                              string
		RecipientCount                                                             int
		CanManage, CanCancel, CanRetry                                             bool
		Subject, Text, HTML, Recipients, CC, BCC, AttachmentIDs, ProviderMessageID json.RawMessage
	}
	type adminPage struct {
		Data []adminEntry
		Meta struct {
			Total                          int
			NextPageToken, LatestUpdatedAt string
		}
	}
	adminLog := func(route string) adminPage {
		t.Helper()
		var page adminPage
		request(peer, "GET", settingsPath+route, "", 200, &page)
		return page
	}
	for _, route := range []string{"syncRuns", "submissions"} {
		path := route + "?pageSize=1&userId=" + url.QueryEscape(listed.UserID)
		a := adminLog(path)
		if len(a.Data) != 1 || a.Meta.Total < len(profiles) || a.Meta.NextPageToken == "" || a.Meta.LatestUpdatedAt == "" {
			t.Fatalf("%s missing first page", route)
		}
		b := adminLog(path + "&pageToken=" + url.QueryEscape(a.Meta.NextPageToken))
		if len(b.Data) != 1 || a.Data[0].ID == b.Data[0].ID || a.Data[0].CanManage || b.Data[0].CanManage {
			t.Fatalf("%s cursor or permission mismatch", route)
		}
		if p := adminLog(route + "?userId=" + url.QueryEscape(peerReply.User.ID)); p.Meta.Total != 0 || len(p.Data) != 0 {
			t.Fatal("administrator member filter ignored")
		}
		request(peer, "GET", settingsPath+route+"?page=1", "", 400, nil)
		request(peer, "GET", settingsPath+route+"?pageToken=invalid", "", 400, nil)
	}
	checkAdminLog := func(allowed bool) {
		t.Helper()
		page := adminLog("submissions?status=pending&accountId=" + box.accountID)
		if len(page.Data) != 2 || page.Meta.Total != 2 {
			t.Fatal("administrator filter omitted pending submissions")
		}
		for _, entry := range page.Data {
			if entry.CanCancel != allowed || entry.CanRetry || entry.AccountID != box.accountID || entry.RecipientCount != 1 || entry.Subject != nil || entry.Text != nil || entry.HTML != nil || entry.Recipients != nil || entry.CC != nil || entry.BCC != nil || entry.AttachmentIDs != nil || entry.ProviderMessageID != nil {
				t.Fatal("unsafe administrator submission projection")
			}
		}
	}
	checkAdminLog(false)
	for _, op := range []string{"/retry", "/cancel"} {
		request(peer, "POST", settingsPath+"submissions/"+first+op, "", 403, nil)
		request(peer, "POST", settingsPath+"syncRuns/"+box.syncID+op, "", 403, nil)
	}
	grantMailAdmin("manage")
	request(peer, "POST", settingsPath+"providers", "{}", 403, nil)
	request(peer, "PATCH", settingsPath+"providers/demo", "{}", 403, nil)
	request(peer, "DELETE", settingsPath+"providers/demo?revision=0", "", 403, nil)
	request(peer, "PATCH", settingsPath+"runtime", "{}", 403, nil)
	checkAdminLog(true)
	if p := adminLog("syncRuns?pageSize=1"); len(p.Data) != 1 || !p.Data[0].CanManage {
		t.Fatal("sync log omitted management grant")
	}
	request(peer, "POST", settingsPath+"syncRuns/"+box.syncID+"/cancel", "", 400, nil)
	const teamRoot = "mail/management/"
	teamBase := teamRoot + "accounts/" + box.accountID
	teamMessage := teamRoot + box.messagePath[len("mail/"):]
	teamAttachment := teamRoot + box.attachmentPath[len("mail/"):]
	request(peer, "GET", teamAttachment, "", 403, nil)
	for _, path := range []string{teamRoot + "accounts", teamBase + "/folders", teamRoot + "messages", teamMessage} {
		request(peer, "GET", path, "", 403, nil)
	}
	request(owner, "POST", permissionSets, `{"key":"mail-team-view","title":"Team reader","grants":[{"resource":{"type":"resource","id":"mail.team"},"actions":[{"action":"view"}]}]}`, 201, nil)
	request(owner, "POST", permissionSets+"/mail-team-view/assignments", fmt.Sprintf(`{"subject":{"type":"user","id":%q}}`, peerReply.User.ID), 201, nil)
	var teamAccounts mailPluginData[[]struct {
		ID, UserID, OwnerName, Address        string
		Provider, Scopes, CredentialReference json.RawMessage
	}]
	request(peer, "GET", teamRoot+"accounts", "", 200, &teamAccounts)
	if len(teamAccounts.Data) != len(profiles) {
		t.Fatal("team mailbox count")
	}
	for _, item := range teamAccounts.Data {
		if item.OwnerName != "testroot" || item.UserID != listed.UserID || item.Address == "" || item.Provider != nil || item.Scopes != nil || item.CredentialReference != nil {
			t.Fatal("invalid team account projection")
		}
	}
	var folders mailPluginData[[]struct{ ProviderFolderID string }]
	request(peer, "GET", teamBase+"/folders", "", 200, &folders)
	if len(folders.Data) == 0 {
		t.Fatal("missing team folders")
	}
	type teamRow struct {
		ID                  string
		Note, DraftConflict json.RawMessage
		Todo, Draft, Starred bool
		LabelIDs            []string
	}
	var personal, shared mailPluginData[teamRow]
	request(owner, "PATCH", box.messagePath, `{"note":"private","todo":true}`, 200, &personal)
	if personal.Data.Note == nil || !personal.Data.Todo {
		t.Fatal("owner annotation was lost")
	}
	request(peer, "GET", teamMessage, "", 200, &shared)
	assertAttachment(t, peer, teamAttachment)
	if shared.Data.ID == "" || shared.Data.ID != personal.Data.ID || shared.Data.Todo || shared.Data.Note != nil || shared.Data.DraftConflict != nil {
		t.Fatal("private owner data in team message")
	}
	request(peer, "GET", box.messagePath, "", 404, nil)
	request(peer, "POST", teamRoot+"messages/batchApply", `{}`, 403, nil)
	var draft mailPluginData[teamRow]
	request(owner, "POST", "mail/messages/saveDraft", fmt.Sprintf(`{"accountId":%q,"identityId":%q,"subject":"Unsent draft","text":"Private text","idempotencyKey":"team-private-draft"}`, box.accountID, identities.Data[0].ID), 200, &draft)
	if !draft.Data.Draft || draft.Data.ID == "" {
		t.Fatal("missing private draft")
	}
	request(peer, "GET", teamBase+"/messages/"+draft.Data.ID, "", 404, nil)
	request(peer, "GET", teamBase+"/messages/"+draft.Data.ID+"/attachments/absent", "", 404, nil)
	var pageTeam struct {
		Data []teamRow
		Meta struct{ Total int }
	}
	queryTeam := teamRoot + "messages?accountId=" + box.accountID + "&userId=" + url.QueryEscape(listed.UserID)
	request(peer, "GET", queryTeam+"&q=Unsent", "", 200, &pageTeam)
	if len(pageTeam.Data) != 0 || pageTeam.Meta.Total != 0 {
		t.Fatal("team draft visible in search")
	}
	request(peer, "GET", queryTeam+"&folderId=demo-inbox&pageSize=2&page=2", "", 200, &pageTeam)
	if len(pageTeam.Data) != 2 || pageTeam.Meta.Total != 4 {
		t.Fatal("team paging did not match the selected mailbox")
	}
	request(peer, "GET", teamRoot+"messages?userId="+url.QueryEscape(peerReply.User.ID)+"&accountId="+box.accountID, "", 200, &pageTeam)
	if len(pageTeam.Data) != 0 || pageTeam.Meta.Total != 0 {
		t.Fatal("team query escaped the selected owner")
	}

	request(owner, "POST", permissionSets, `{"key":"mail-team-process","title":"Team processor","grants":[{"resource":{"type":"resource","id":"mail.team"},"actions":[{"action":"process"}]}]}`, 201, nil)
	request(owner, "POST", permissionSets+"/mail-team-process/assignments", fmt.Sprintf(`{"subject":{"type":"user","id":%q}}`, peerReply.User.ID), 201, nil)
	const batchPath = teamRoot + "messages/batchApply"
	request(peer, "POST", batchPath, `{"action":"star","items":[]}`, 400, nil)
	var batch mailPluginData[struct {
		Succeeded, Failed int
		Items             []struct {
			MessageID, Status string
			Error             struct{ Code string }
		}
	}]
	request(peer, "POST", batchPath, fmt.Sprintf(`{"action":"star","items":[{"accountId":%q,"messageId":%q},{"accountId":%q,"messageId":%q},{"accountId":%q,"messageId":%q}]}`, box.accountID, draft.Data.ID, box.accountID, personal.Data.ID, mailboxes[profiles[1].name].accountID, personal.Data.ID), 200, &batch)
	if batch.Data.Succeeded != 1 || batch.Data.Failed != 2 || len(batch.Data.Items) != 3 || batch.Data.Items[0].MessageID != draft.Data.ID || batch.Data.Items[0].Error.Code != "MAIL_MANAGEMENT_ACTION_FAILED" || batch.Data.Items[1].Status != "succeeded" || batch.Data.Items[2].Status != "failed" {
		t.Fatal("team action failed to isolate draft, success and mismatched account")
	}
	request(owner, "GET", box.messagePath, "", 200, &personal)
	if !personal.Data.Starred || !personal.Data.Todo || string(personal.Data.Note) != `"private"` {
		t.Fatal("team star lost owner-only fields")
	}
	var savedDraft mailPluginData[teamRow]
	request(owner, "GET", "mail/accounts/"+box.accountID+"/messages/"+draft.Data.ID, "", 200, &savedDraft)
	if !savedDraft.Data.Draft || savedDraft.Data.Starred {
		t.Fatal("team modified a draft")
	}
	request(peer, "PATCH", box.messagePath, `{"todo":false}`, 404, nil)
	request(owner, "PATCH", box.messagePath, `{"todo":false,"note":null,"starred":false}`, 200, nil)

	draftPath := "mail/accounts/" + box.accountID + "/messages/" + draft.Data.ID
	const saveDraftPath = "mail/messages/saveDraft"
	resolvePath := draftPath + "/resolveDraftConflict"
	editDraft := fmt.Sprintf(`{"accountId":%q,"identityId":%q,"draftMessageId":%q,"draftRevision":2,"to":[{"address":"safe@example.test"}],"bcc":[{"address":"hidden@example.test"}],"subject":"Updated draft","text":"Local edit","idempotencyKey":"edit-draft"}`, box.accountID, identities.Data[0].ID, draft.Data.ID)
	request(peer, "POST", saveDraftPath, editDraft, 400, nil)
	request(peer, "POST", resolvePath, `{"action":"useRemote"}`, 404, nil)
	request(owner, "POST", resolvePath, `{"action":"keepLocal"}`, 400, nil)
	if _, err := app.db.ExecContext(ctx, `ALTER TABLE mail_message_participants ADD CONSTRAINT reject_draft_update CHECK (address!='safe@example.test') NOT VALID`); err != nil {
		t.Fatal(err)
	}
	request(owner, "POST", saveDraftPath, editDraft, 500, nil)
	if _, err := app.db.ExecContext(ctx, `ALTER TABLE mail_message_participants DROP CONSTRAINT reject_draft_update`); err != nil {
		t.Fatal(err)
	}
	var current mailPluginData[struct {
		ID, Subject, Text string
		DraftConflict     json.RawMessage
	}]
	request(owner, "GET", draftPath, "", 200, &current)
	if current.Data.Subject != "Unsent draft" || current.Data.Text != "Private text" {
		t.Fatal("failed participant write committed draft content")
	}
	request(owner, "POST", saveDraftPath, editDraft, 200, &current)
	if current.Data.ID != draft.Data.ID || current.Data.Subject != "Updated draft" {
		t.Fatal("same revision could not be retried after rollback")
	}
	request(owner, "POST", saveDraftPath, editDraft, 409, nil)
	var indexed bool
	if err := app.db.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE address='safe@example.test')=1 AND count(*) FILTER (WHERE address='hidden@example.test')=0 FROM mail_message_participants WHERE message_id=?`, draft.Data.ID).Scan(&indexed); err != nil || !indexed {
		t.Fatal("draft participant privacy or indexing failure", err)
	}
	for _, tc := range []struct{ action, subject, text string }{{"keepLocal", "Updated draft", "Local edit"}, {"useRemote", "Remote draft", "Remote edit"}} {
		if _, err := app.db.ExecContext(ctx, `UPDATE mail_messages SET draft_conflict='{"detectedAt":"2026-01-01T00:00:00.000Z","remote":{"providerMessageId":"remote-draft","to":[],"cc":[],"bcc":[],"subject":"Remote draft","text":"Remote edit","attachments":[]}}' WHERE id=? AND draft`, draft.Data.ID); err != nil {
			t.Fatal(err)
		}
		request(owner, "POST", resolvePath, fmt.Sprintf(`{"action":%q}`, tc.action), 200, &current)
		if current.Data.ID != draft.Data.ID || current.Data.Subject != tc.subject || current.Data.Text != tc.text || len(current.Data.DraftConflict) != 0 {
			t.Fatal("wrong conflict resolution", tc.action)
		}
		var resolved bool
		if err := app.db.QueryRowContext(ctx, `SELECT draft_conflict IS NULL AND length(remote_draft_fingerprint)=64 FROM mail_messages WHERE id=?`, draft.Data.ID).Scan(&resolved); err != nil || !resolved {
			t.Fatal("unresolved draft conflict", err)
		}
		request(owner, "POST", resolvePath, `{"action":"keepLocal"}`, 400, nil)
	}
	const moveBody = `{"providerFolderId":"demo-sent"}`
	request(peer, "DELETE", draftPath, "", 404, nil)
	request(peer, "POST", draftPath+"/move", moveBody, 404, nil)
	request(owner, "POST", draftPath+"/move", moveBody, 400, nil)
	var scheduledDraft mailPluginData[job]
	request(owner, "POST", "mail/messages/send", fmt.Sprintf(`{"accountId":%q,"identityId":%q,"draftMessageId":%q,"to":[{"address":%q}],"subject":"Unsent draft","text":"Private text","idempotencyKey":"team-draft-scheduled","scheduledAt":%q}`, box.accountID, identities.Data[0].ID, draft.Data.ID, recipient, time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)), 200, &scheduledDraft)
	if scheduledDraft.Data.Status != "pending" || scheduledDraft.Data.ID == "" {
		t.Fatal("draft was not scheduled")
	}
	request(owner, "GET", draftPath, "", 200, &current)
	if current.Data.ID != draft.Data.ID || current.Data.Subject != "Unsent draft" || current.Data.Text != "Private text" {
		t.Fatal("scheduled draft does not match the queued message")
	}
	scheduledSnapshot := current.Data
	accountPath := accountsPath + "/" + box.accountID
	previewPath := accountPath + "/previewSyncFolders"
	const selectSent = `{"syncFolderIds":["demo-sent","demo-sent"]}`
	request(peer, "PATCH", accountPath, selectSent, 404, nil)
	request(peer, "POST", previewPath, selectSent, 404, nil)
	request(owner, "POST", previewPath, `{"syncFolderIds":[]}`, 400, nil)
	request(owner, "PATCH", accountPath, `{"syncFolderIds":["missing"]}`, 400, nil)
	var preview mailPluginData[struct{ RemovedMessageCount int }]
	request(owner, "POST", previewPath, selectSent, 200, &preview)
	if preview.Data.RemovedMessageCount != 4 {
		t.Fatalf("unexpected removal preview: %d", preview.Data.RemovedMessageCount)
	}
	var oldRun string
	if err := app.db.QueryRowContext(ctx, `INSERT INTO mail_sync_runs(id,account_id,requested_by,mode,phase,status,active_key,revision,policy,created_at,updated_at) SELECT gen_random_uuid(),account_id,requested_by,'incremental','preparing','pending',account_id::text,7,policy,now(),now() FROM mail_sync_runs WHERE id=? RETURNING id`, box.syncID).Scan(&oldRun); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.ExecContext(ctx, `ALTER TABLE mail_outbox ADD CONSTRAINT reject_folder_sync CHECK (type!='syncMailbox') NOT VALID`); err != nil {
		t.Fatal(err)
	}
	request(owner, "PATCH", accountPath, selectSent, 500, nil)
	if _, err := app.db.ExecContext(ctx, `ALTER TABLE mail_outbox DROP CONSTRAINT reject_folder_sync`); err != nil {
		t.Fatal(err)
	}
	var preserved bool
	if err := app.db.QueryRowContext(ctx, `SELECT a.sync_folder_ids IS NULL AND r.revision=7 AND r.status='pending' AND r.active_key IS NOT NULL FROM mail_sync_runs r JOIN mail_accounts a ON a.id=r.account_id WHERE r.id=?`, oldRun).Scan(&preserved); err != nil || !preserved {
		t.Fatal("failed replacement changed sync state", err)
	}
	request(owner, "GET", box.messagePath, "", 200, nil)
	var selected mailPluginData[struct {
		SyncFolderIDs []string
		SyncRun       job
	}]
	request(owner, "PATCH", accountPath, selectSent, 200, &selected)
	newRun := selected.Data.SyncRun
	if len(selected.Data.SyncFolderIDs) != 1 || selected.Data.SyncFolderIDs[0] != "demo-sent" || newRun.ID == "" || newRun.Mode != "initial" || newRun.AccountID != box.accountID {
		t.Fatal("incorrect replacement job")
	}
	var previous mailPluginData[job]
	request(owner, "GET", "me/mail/syncRuns/"+oldRun, "", 200, &previous)
	if previous.Data.Status != "cancelled" {
		t.Fatal("prior job not cancelled")
	}
	waitForJob(t, newRun.ID, "completed", func() job {
		var next mailPluginData[job]
		request(owner, "GET", "me/mail/syncRuns/"+newRun.ID, "", 200, &next)
		return next.Data
	})
	request(owner, "GET", box.messagePath, "", 404, nil)
	request(owner, "GET", box.sentPath, "", 200, nil)
	request(owner, "GET", draftPath, "", 200, &current)
	if current.Data.ID != scheduledSnapshot.ID || current.Data.Subject != scheduledSnapshot.Subject || current.Data.Text != scheduledSnapshot.Text {
		t.Fatal("scheduled draft lost after folder cleanup")
	}
	request(owner, "POST", saveDraftPath, editDraft, 400, nil)
	request(owner, "POST", resolvePath, `{"action":"keepLocal"}`, 400, nil)
	request(owner, "DELETE", draftPath+"?permanently=true", "", 400, nil)
	request(owner, "POST", draftPath+"/move", moveBody, 400, nil)
	request(owner, "POST", "mail/submissions/"+scheduledDraft.Data.ID+"/cancel", "", 200, nil)
	request(owner, "DELETE", draftPath, "", 204, nil)
	request(owner, "GET", draftPath, "", 404, nil)
	request(owner, "DELETE", draftPath, "", 404, nil)
	request(owner, "POST", "mail/messages/saveDraft", fmt.Sprintf(`{"accountId":%q,"identityId":%q,"subject":"Unsent draft","text":"Late write","idempotencyKey":"team-private-draft"}`, box.accountID, identities.Data[0].ID), 409, nil)

	sendPath := "mail/submissions/" + first
	request(peer, "POST", sendPath+"/retry", "", 403, nil)
	request(peer, "POST", sendPath+"/cancel", "", 403, nil)
	request(owner, "POST", permissionSets, `{"key":"mail-acceptance-sender","title":"Mail acceptance sender","grants":[{"resource":{"type":"resource","id":"mail.workspace"},"actions":[{"action":"send"}]}]}`, 201, nil)
	request(owner, "POST", permissionSets+"/mail-acceptance-sender/assignments", fmt.Sprintf(`{"subject":{"type":"user","id":%q}}`, peerReply.User.ID), 201, nil)
	request(peer, "POST", bulkPath, body, 400, nil)
	for _, op := range []string{"/retry", "/cancel"} {
		request(peer, "POST", sendPath+op, "", 404, nil)
		request(peer, "POST", "mail/syncRuns/"+box.syncID+op, "", 404, nil)
		request(owner, "POST", "mail/syncRuns/"+box.syncID+op, "", 400, nil)
	}
	request(owner, "POST", sendPath+"/retry", "", 400, nil)
	var reply mailPluginData[job]
	request(owner, "POST", sendPath+"/cancel", "", 200, &reply)
	if reply.Data.ID != first || reply.Data.Status != "cancelled" {
		t.Fatal("scheduled cancellation failed")
	}
	request(owner, "POST", sendPath+"/cancel", "", 400, nil)
	request(owner, "POST", sendPath+"/retry", "", 400, nil)
	checkEvents := func(id, status string, live, retired int) {
		t.Helper()
		var state string
		var pending, dead int
		if err := app.db.QueryRowContext(ctx, `SELECT s.status,count(*) FILTER (WHERE o.status!='dead'),count(*) FILTER (WHERE o.status='dead') FROM mail_submissions s JOIN mail_outbox o ON o.aggregate_id=s.id AND o.type='sendScheduledMail' WHERE s.id=? GROUP BY s.status`, id).Scan(&state, &pending, &dead); err != nil {
			t.Fatal(err)
		}
		if state != status || pending != live || dead != retired {
			t.Fatalf("submission state=%s live=%d retired=%d", state, pending, dead)
		}
	}
	checkEvents(first, "cancelled", 0, 1)
	if _, err := app.db.ExecContext(ctx, `UPDATE mail_submissions SET status='failed' WHERE id=?`, second); err != nil {
		t.Fatal(err)
	}
	retryPath := "mail/submissions/" + second + "/retry"
	if _, err := app.db.ExecContext(ctx, `ALTER TABLE mail_outbox ADD CONSTRAINT reject_test_retry CHECK (deduplication_key NOT LIKE 'retry-send:%') NOT VALID`); err != nil {
		t.Fatal(err)
	}
	request(owner, "POST", retryPath, "", 500, nil)
	checkEvents(second, "failed", 1, 0)
	if _, err := app.db.ExecContext(ctx, `ALTER TABLE mail_outbox DROP CONSTRAINT reject_test_retry`); err != nil {
		t.Fatal(err)
	}
	request(owner, "POST", retryPath, "", 200, &reply)
	if reply.Data.ID != second || reply.Data.Status != "pending" {
		t.Fatal("failed submission did not return to pending")
	}
	checkEvents(second, "pending", 1, 1)
	request(owner, "POST", retryPath, "", 400, nil)
	request(owner, "POST", "mail/submissions/"+second+"/cancel", "", 200, nil)
	checkEvents(second, "cancelled", 0, 2)

	batchBody := fmt.Sprintf(`{"accountId":%q,"identityId":%q,"recipients":[{"address":"first@example.test"},{"address":"second@example.test"}],"subject":"Offline batch","text":"Scheduled offline","scheduledAt":%q,"idempotencyKey":"admin-batch"}`, box.accountID, identities.Data[0].ID, time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano))
	request(owner, "POST", "mail/messages/sendBulk", batchBody, 200, nil)
	page := adminLog("submissions?accountId=" + box.accountID + "&status=pending")
	if page.Meta.Total != 2 || len(page.Data) != 2 {
		t.Fatal("managed batch not found")
	}
	for i, item := range page.Data {
		path := settingsPath + "submissions/" + item.ID
		if i == 0 {
			if _, err := app.db.ExecContext(ctx, `UPDATE mail_submissions SET status='failed',error='{"code":"MAIL_FAILED","category":"permanent","retryable":false,"recipients":{"accepted":["private@example.test"]}}' WHERE id=?`, item.ID); err != nil {
				t.Fatal(err)
			}
			failed := adminLog("submissions?accountId=" + box.accountID + "&status=failed")
			if len(failed.Data) != 1 || !failed.Data[0].CanRetry || failed.Data[0].Error.Code != "MAIL_FAILED" || failed.Data[0].Error.Recipients != nil {
				t.Fatal("failure disclosed recipients or could not be retried")
			}
			var retried mailPluginData[adminEntry]
			request(peer, "POST", path+"/retry", "", 200, &retried)
			if retried.Data.ID != item.ID || retried.Data.RecipientCount != 1 || !retried.Data.CanCancel || retried.Data.Subject != nil || retried.Data.Recipients != nil {
				t.Fatal("unsafe retry result")
			}
			checkEvents(item.ID, "pending", 1, 1)
		}
		request(peer, "POST", path+"/cancel", "", 200, nil)
		checkEvents(item.ID, "cancelled", 0, 2-i)
		request(peer, "POST", path+"/cancel", "", 400, nil)
	}

	removalBox := mailboxes[profiles[2].name]
	removalPath := accountsPath + "/" + removalBox.accountID
	request(peer, "DELETE", removalPath, "", 404, nil)
	execRemoval := func(sql string, args ...any) {
		t.Helper()
		if _, err := app.db.ExecContext(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	execRemoval(`ALTER TABLE mail_account_removals ADD CONSTRAINT reject_removal CHECK(false) NOT VALID`)
	request(owner, "DELETE", removalPath, "", 500, nil)
	execRemoval(`ALTER TABLE mail_account_removals DROP CONSTRAINT reject_removal`)
	var activeRemoval string
	if err := app.db.QueryRowContext(ctx, `INSERT INTO mail_sync_runs(id,account_id,requested_by,mode,phase,status,active_key,revision,policy,created_at,updated_at) SELECT gen_random_uuid(),r.account_id,r.requested_by,'incremental','preparing','pending',r.account_id::text,7,r.policy,now(),now() FROM mail_sync_runs r JOIN mail_accounts a ON r.account_id=a.id WHERE r.id=? AND a.status='active' RETURNING id`, removalBox.syncID).Scan(&activeRemoval); err != nil {
		t.Fatal("removal enqueue failure did not preserve active account", err)
	}
	execRemoval(`INSERT INTO mail_message_participants(account_id,message_id,role,address,domain) SELECT account_id,id,'to','entry'||lpad(i::text,3,'0')||'@cleanup.test','cleanup.test' FROM (SELECT id,account_id FROM mail_messages WHERE account_id=? LIMIT 1) msg CROSS JOIN generate_series(1,501) i`, removalBox.accountID)
	execRemoval(`CREATE FUNCTION reject_participant_removal() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF OLD.address='entry240@cleanup.test' THEN RAISE EXCEPTION 'reject participant cleanup'; END IF; RETURN OLD; END $$`)
	execRemoval(`CREATE TRIGGER reject_removal BEFORE DELETE ON mail_message_participants FOR EACH ROW EXECUTE FUNCTION reject_participant_removal()`)
	request(owner, "DELETE", removalPath, "", 202, nil)
	awaitRemoval := func(check string) {
		t.Helper()
		deadline := time.NewTimer(15 * time.Second)
		defer deadline.Stop()
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			var done bool
			if err := app.db.QueryRowContext(ctx, check, removalBox.accountID).Scan(&done); err != nil {
				t.Fatal(err)
			}
			if done {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-deadline.C:
				t.Fatal("mail removal did not reach expected state")
			case <-tick.C:
			}
		}
	}
	awaitRemoval(`SELECT EXISTS (SELECT 1 FROM mail_account_removals WHERE account_id=? AND failed AND lease_token IS NULL AND available_at>now())`)
	var intact bool
	if err := app.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM mail_message_participants WHERE account_id=? AND domain='cleanup.test')=501 AND EXISTS(SELECT 1 FROM mail_sync_runs WHERE id=? AND status='cancelled' AND revision=8 AND active_key IS NULL)`, removalBox.accountID, activeRemoval).Scan(&intact); err != nil || !intact {
		t.Fatal("removal did not roll back the partial batch or cancel the active run", err)
	}
	execRemoval(`DROP TRIGGER reject_removal ON mail_message_participants`)
	execRemoval(`DROP FUNCTION reject_participant_removal()`)
	execRemoval(`UPDATE mail_account_removals SET lease_token='other-worker',lease_expires_at=now()+interval '1 hour', available_at=now() WHERE account_id=?`, removalBox.accountID)
	request(owner, "DELETE", removalPath, "", 202, nil)
	if err := app.db.QueryRowContext(ctx, `SELECT failed AND lease_token='other-worker' FROM mail_account_removals WHERE account_id=?`, removalBox.accountID).Scan(&intact); err != nil || !intact {
		t.Fatal("repeated disconnect reset an existing removal", err)
	}
	execRemoval(`UPDATE mail_account_removals SET lease_expires_at=now()-interval '1 second' WHERE account_id=?`, removalBox.accountID)
	awaitRemoval(`SELECT NOT EXISTS(SELECT 1 FROM mail_accounts WHERE id=?)`)
	request(owner, "DELETE", removalPath, "", 404, nil)
	request(owner, "GET", box.sentPath, "", 200, nil)
	if err := app.db.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM mail_account_removals WHERE account_id=?) AND NOT EXISTS(SELECT 1 FROM mail_message_participants WHERE account_id=?) AND NOT EXISTS(SELECT 1 FROM mail_credentials c WHERE purpose='account' AND NOT EXISTS(SELECT 1 FROM mail_accounts a WHERE a.credential_reference=c.reference))`, removalBox.accountID, removalBox.accountID).Scan(&intact); err != nil || !intact {
		t.Fatal("removed account left a task, address index or credential", err)
	}
}
