package mailtransport

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

func TestProviderRegistryOwnership(t *testing.T) {
	var unavailable *Registry
	if found, ok := unavailable.Lookup("fixture"); ok || found.Type != "" || len(unavailable.List()) != 0 {
		t.Fatal("a nil registry should have no providers")
	}
	adapter := func(context.Context, string, Account, any, any) error { return nil }
	if release, err := unavailable.Register(Provider{Type: "fixture", Invoke: adapter}); err == nil || release != nil {
		t.Fatal("a nil registry must reject registration")
	}
	var registry Registry
	for _, native := range []string{"gmail", "microsoft", "imap-smtp"} {
		if _, err := registry.Register(Provider{Type: native, Invoke: adapter}); err == nil {
			t.Fatalf("registered provider shadowing %s", native)
		}
	}
	capabilities := map[string]bool{"receive": true}
	provider := Provider{Type: "fixture", Label: "Fixture", Capabilities: capabilities, Invoke: adapter}
	release, err := registry.Register(provider)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Register(provider); err == nil {
		t.Fatal("duplicate provider registration succeeded")
	}
	if _, err := registry.Register(Provider{Type: "another", Invoke: adapter}); err != nil {
		t.Fatal(err)
	}
	if list := registry.List(); len(list) != 2 || list[0].Type != provider.Type || list[1].Type != "another" {
		t.Fatal("providers are not in registration order")
	}
	capabilities["receive"] = false
	registry.List()[0].Capabilities["receive"] = false
	stored, ok := registry.Lookup(provider.Type)
	if !ok || !stored.Capabilities["receive"] {
		t.Fatal("external mutation reached registered capabilities")
	}
	release()
	if _, ok := registry.Lookup(provider.Type); ok {
		t.Fatal("released provider remained registered")
	}
	if _, err := registry.Register(provider); err != nil {
		t.Fatal(err)
	}
	release()
	if _, ok := registry.Lookup(provider.Type); !ok {
		t.Fatal("a stale release removed the replacement provider")
	}
	if list := registry.List(); len(list) != 2 || list[0].Type != "another" || list[1].Type != provider.Type {
		t.Fatal("replacement provider was not appended after the surviving provider")
	}
}

func TestProviderClientWireContract(t *testing.T) {
	ctx := context.Background()
	account := Account{ID: "account-id", Address: "sender@example.test", CredentialReference: "sealed-ref", ProviderName: "alias"}
	type call struct{ method, input, result string }
	calls := []call{
		{"connect", `{"address":"sender@example.test","displayName":"Sender"}`, `{"address":"sender@example.test","displayName":"Sender","authorizationSubject":"sender@example.test","credential":{"provider":"fixture"}}`},
		{"listFolders", `{"limit":50}`, `{"folders":[{"providerFolderId":"inbox"}],"nextCursor":"folder-page-2"}`},
		{"listFolders", `{"limit":50,"cursor":"folder-page-2"}`, `{"folders":[{"providerFolderId":"sent"}]}`},
		{"getCurrentSyncCursor", `null`, `{"value":"baseline"}`},
		{"listMessages", `{"providerFolderIds":["inbox"],"receivedAfter":"2026-01-02","baselineCursor":{"value":"baseline"},"cursor":"history-page","limit":2}`, `{"messages":[{"providerMessageId":"from-inbox","subject":"Example"}],"nextCursor":"more-history","syncCursor":{"value":"baseline"}}`},
		{"listChanges", `{"cursor":{"value":"baseline"},"knownProviderMessageIds":["from-inbox"],"limit":50}`, `{"deletedProviderMessageIds":["gone"],"nextCursor":{"value":"change-page"},"hasMore":true}`},
		{"listChanges", `{"cursor":{"value":"change-page"},"limit":50}`, `{"removedFromFolders":[{"providerMessageId":"moved","providerFolderId":"inbox"}],"nextCursor":{"value":"last-checkpoint"},"hasMore":false}`},
		{"getMessage", `{"providerMessageId":"from-inbox"}`, `{"providerMessageId":"from-inbox","text":"Retrieved","attachments":[{"providerAttachmentId":"blob","size":3}]}`},
		{"getAttachment", `{"providerMessageId":"from-inbox","providerAttachmentId":"blob"}`, `{"fileName":"payload.bin","contentType":"application/octet-stream","size":3,"content":"AAEC"}`},
		{"setRead", `{"providerMessageId":"from-inbox","value":true}`, ""},
		{"setStarred", `{"providerMessageId":"from-inbox","value":false}`, ""},
		{"sendMessage", `{"trackingId":"submission-id","identity":{"accountId":"account-id","address":"sender@example.test","displayName":"Sender","isPrimary":true,"canSend":true},"message":{"to":[{"address":"recipient@example.test"}],"cc":[],"bcc":[],"subject":"Subject","text":"Body","references":[],"attachments":[{"providerAttachmentId":"","fileName":"payload.bin","contentType":"application/octet-stream","size":3,"inline":false,"content":"AAEC"}]}}`, `{"status":"accepted","providerMessageId":"sent-message","internetMessageId":"<sent-message@example.test>"}`},
	}
	provider := Provider{Type: "fixture", Invoke: func(_ context.Context, method string, gotAccount Account, input, output any) error {
		t.Helper()
		if len(calls) == 0 {
			t.Fatalf("unexpected provider call %s", method)
		}
		want := calls[0]
		calls = calls[1:]
		wantAccount := account
		if method == "connect" {
			wantAccount = Account{ProviderName: account.ProviderName}
		}
		if method != want.method || gotAccount != wantAccount {
			t.Fatalf("provider call %s with account %+v, expected %s with account %+v", method, gotAccount, want.method, wantAccount)
		}
		actual, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		var gotWire, wantWire any
		if err := json.Unmarshal(actual, &gotWire); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(want.input), &wantWire); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(gotWire, wantWire) {
			t.Fatalf("%s input = %s, expected %s", method, actual, want.input)
		}
		if want.result == "" {
			if output != nil {
				t.Fatalf("%s should not decode a response body", method)
			}
			return nil
		}
		return json.Unmarshal([]byte(want.result), output)
	}}
	client := NewProviderClient(provider, func(_ context.Context, got Account) (Credential, error) {
		if got != account {
			t.Fatalf("credential resolver received %+v, expected %+v", got, account)
		}
		return Credential{Provider: provider.Type}, nil
	})
	connected, err := provider.Connect(ctx, account.Address, "Sender", account.ProviderName)
	if err != nil || connected.Address != account.Address || connected.DisplayName != "Sender" || connected.AuthorizationSubject != account.Address || connected.Credential.Provider != provider.Type {
		t.Fatalf("connect = %+v, %v", connected, err)
	}
	folders, err := client.ListFolders(ctx, account)
	if err != nil || len(folders) != 2 || folders[0].ProviderFolderID != "inbox" || folders[1].ProviderFolderID != "sent" {
		t.Fatalf("list folders = %+v, %v", folders, err)
	}
	cursor, err := client.GetCurrentSyncCursor(ctx, account)
	if err != nil || cursor != "baseline" {
		t.Fatalf("current sync cursor = %q, %v", cursor, err)
	}
	page, err := client.ListMessages(ctx, account, ListOptions{FolderIDs: []string{"inbox"}, ReceivedAfter: "2026-01-02", BaselineCursor: cursor, Cursor: "history-page", Limit: 2})
	if err != nil || len(page.Messages) != 1 || page.Messages[0].ProviderMessageID != "from-inbox" || page.NextCursor != "more-history" || page.SyncCursor != cursor {
		t.Fatalf("list messages = %+v, %v", page, err)
	}
	page, err = client.ListChanges(ctx, account, ListOptions{Cursor: cursor, KnownProviderMessageIDs: []string{"from-inbox"}})
	if err != nil || !reflect.DeepEqual(page.DeletedProviderMessageIDs, []string{"gone"}) || page.NextCursor != "change-page" {
		t.Fatalf("list changes = %+v, %v", page, err)
	}
	page, err = client.ListChanges(ctx, account, ListOptions{Cursor: page.NextCursor})
	if err != nil || page.NextCursor != "" || page.SyncCursor != "last-checkpoint" || !reflect.DeepEqual(page.RemovedFromFolders, []FolderRemoval{{ProviderMessageID: "moved", ProviderFolderID: "inbox"}}) {
		t.Fatalf("last change page = %+v, %v", page, err)
	}
	message, err := client.GetMessage(ctx, account, "from-inbox")
	if err != nil || message.Text != "Retrieved" || message.ProviderMessageID != "from-inbox" || len(message.Attachments) != 1 || message.Attachments[0].ProviderAttachmentID != "blob" {
		t.Fatal("message content or attachment metadata lost", err)
	}
	attachment, err := client.GetAttachment(ctx, account, "from-inbox", "blob")
	if err != nil || attachment.ProviderAttachmentID != "blob" || attachment.FileName != "payload.bin" || string(attachment.Content) != "\x00\x01\x02" {
		t.Fatalf("attachment = %+v, %v", attachment, err)
	}
	if err := client.SetRead(ctx, account, "from-inbox", true); err != nil {
		t.Fatal(err)
	}
	if err := client.SetStarred(ctx, account, "from-inbox", false); err != nil {
		t.Fatal(err)
	}
	attachment.ProviderAttachmentID = ""
	sent, err := client.Send(ctx, account, Submission{TrackingID: "submission-id", Identity: Address{Address: account.Address, Name: "Sender"}, To: []Address{{Address: "recipient@example.test"}}, Subject: "Subject", Text: "Body", Attachments: []Attachment{attachment}})
	if err != nil || sent.Status != "accepted" || sent.ProviderMessageID != "sent-message" || sent.InternetMessageID != "<sent-message@example.test>" {
		t.Fatalf("send = %+v, %v", sent, err)
	}
	if len(calls) != 0 {
		t.Fatalf("provider was never called for %s", calls[0].method)
	}
}

func TestProviderClientRejectsUnscopedCredentials(t *testing.T) {
	ctx := context.Background()
	provider := Provider{Type: "fixture", Invoke: func(_ context.Context, method string, _ Account, _, _ any) error {
		t.Fatalf("bad credentials reached %s", method)
		return nil
	}}
	for _, marker := range []string{"", "other-provider"} {
		client := NewProviderClient(provider, func(context.Context, Account) (Credential, error) {
			return Credential{Provider: marker, Username: "username", Password: "password"}, nil
		})
		if _, err := client.ListFolders(ctx, testAccount); !errors.Is(err, ErrCredentials) {
			t.Fatalf("credential marker %q: %v", marker, err)
		}
	}
}

func TestProviderClientOptionalOperations(t *testing.T) {
	ctx := context.Background()
	unsupported := &ProviderError{Code: "MAIL_PROVIDER_OPERATION_UNSUPPORTED", Message: "Optional adapter operation", Category: "provider"}
	client := NewProviderClient(Provider{Type: "fixture", Invoke: func(_ context.Context, method string, _ Account, _, _ any) error {
		if method != "setRead" && method != "getMessage" {
			t.Fatalf("unexpected adapter invocation for %s", method)
		}
		return unsupported
	}}, func(context.Context, Account) (Credential, error) { return Credential{Provider: "fixture"}, nil })

	if _, err := client.GetMessage(ctx, testAccount, "message"); !errors.Is(err, ErrUnsupported) || err != unsupported {
		t.Fatalf("get message error = %v", err)
	}
	if _, err := client.GetOriginal(ctx, testAccount, "message"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("get original error = %v", err)
	}
	if _, err := client.Move(ctx, testAccount, "message", "folder"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("move error = %v", err)
	}
	if _, err := client.SaveDraft(ctx, testAccount, Submission{}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("save draft error = %v", err)
	}
	if err := client.SetRead(ctx, testAccount, "message", false); !errors.Is(err, ErrUnsupported) || err != unsupported {
		t.Fatalf("set read error = %v", err)
	}
}
