package application

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/apierror"
)

func TestPostgresMailPreferences(t *testing.T) {
	const settings = `{"mail":{"providers":{"demo":{"type":"mail-example"}}}}`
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
		return request(nil, http.MethodPost, "auth/sign-in/username", fmt.Sprintf(`{"username":%q,"password":%q}`, username, password), http.StatusOK, nil)
	}
	owner := signIn(cfg.InitialAdmin.Username, password)
	peerUsername := "m" + strings.ToLower(rand.Text())
	peerPassword := rand.Text()
	var peerReply struct{ User struct{ ID string } }
	request(nil, http.MethodPost, "auth/sign-up/email", fmt.Sprintf(`{"name":"Mail Peer","username":%q,"email":%q,"password":%q}`, peerUsername, peerUsername+"@example.test", peerPassword), http.StatusOK, &peerReply)
	if peerReply.User.ID == "" {
		t.Fatal("sign-up did not return the peer user ID")
	}
	const permissionSets = "authorization/permissionSets"
	request(owner, http.MethodPost, permissionSets, `{"key":"mail-preferences-peer","title":"Mail Preferences Peer","grants":[{"resource":{"type":"resource","id":"mail.workspace"},"actions":[{"action":"use"}]}]}`, http.StatusCreated, nil)
	request(owner, http.MethodPost, permissionSets+"/mail-preferences-peer/assignments", fmt.Sprintf(`{"subject":{"type":"user","id":%q}}`, peerReply.User.ID), http.StatusCreated, nil)
	peer := signIn(peerUsername, peerPassword)

	const (
		accounts  = "me/mail/accounts"
		templates = "me/mail/templates"
		labels    = "me/mail/labels"
		address   = "mail-preferences@example.test"
		initial   = "Preferences Demo"
	)
	var connection mailPluginData[struct{ ID, Address, Status string }]
	connectBody := fmt.Sprintf(`{"type":"mail-example","name":"demo","address":%q,"displayName":%q,"password":%q,"initialSyncReceivedAfter":%q,"syncFolderIds":[]}`,
		address, initial, rand.Text(), time.Now().UTC().AddDate(0, 0, -30).Format(time.RFC3339))
	request(owner, http.MethodPost, accounts+"/connect", connectBody, http.StatusCreated, &connection)
	if connection.Data.ID == "" || connection.Data.Address != address || connection.Data.Status != "active" {
		t.Fatal("offline provider did not return an active account")
	}
	accountID := connection.Data.ID
	accountPath := accounts + "/" + url.PathEscape(accountID)
	identities, signatures := accountPath+"/identities", accountPath+"/signatures"

	type template struct{ ID, Name, Subject, Text, HTML, OwnerID string }
	type label struct{ ID, Name, Color, CreatedAt, UpdatedAt string }
	type identity struct {
		ID, AccountID, Address string
		DisplayName            *string
		IsPrimary, CanSend     bool
	}
	type signature struct {
		ID, AccountID, Name, Text, CreatedAt, UpdatedAt string
		HTML                                           *string
		IsDefault                                      bool
	}
	assertError := func(actor pluginSession, method, path, body string, code int, status apierror.Status, reason, field string) {
		t.Helper()
		var reply apierror.Body
		request(actor, method, path, body, code, &reply)
		if reply.Error.Code != code || reply.Error.Status != status || reply.Error.Reason != reason {
			t.Fatalf("%s %s returned error code %d, status %q, reason %q, want %d, %q, %q", method, path, reply.Error.Code, reply.Error.Status, reply.Error.Reason, code, status, reason)
		}
		if field != "" && (len(reply.Error.FieldViolations) != 1 || reply.Error.FieldViolations[0].Field != field) {
			t.Fatalf("%s %s did not report a violation for %q", method, path, field)
		}
	}

	var createdTemplate, updatedTemplate, removedTemplate mailPluginData[template]
	request(owner, http.MethodPost, templates, `{"name":" Follow-up ","subject":"Original subject","text":"Plain follow-up","html":"<p>Follow-up</p>"}`, http.StatusCreated, &createdTemplate)
	originalTemplate := createdTemplate.Data
	if originalTemplate.ID == "" || originalTemplate.OwnerID == "" || originalTemplate.OwnerID == peerReply.User.ID || originalTemplate.Name != "Follow-up" || originalTemplate.Subject != "Original subject" || originalTemplate.Text != "Plain follow-up" || originalTemplate.HTML != "<p>Follow-up</p>" {
		t.Fatal("template creation returned unexpected fields")
	}
	templatePath := templates + "/" + url.PathEscape(originalTemplate.ID)
	request(owner, http.MethodPatch, templatePath, `{"subject":"Updated subject"}`, http.StatusOK, &updatedTemplate)
	wantTemplate := originalTemplate
	wantTemplate.Subject = "Updated subject"
	if updatedTemplate.Data != wantTemplate {
		t.Fatal("template patch did not preserve the omitted fields")
	}
	request(owner, http.MethodPost, templates, `{"name":"Temporary template","subject":"Temporary subject"}`, http.StatusCreated, &removedTemplate)
	if removedTemplate.Data.ID == "" || removedTemplate.Data.ID == wantTemplate.ID {
		t.Fatal("temporary template did not receive its own ID")
	}
	request(owner, http.MethodDelete, templates+"/"+url.PathEscape(removedTemplate.Data.ID), "", http.StatusNoContent, nil)
	assertError(owner, http.MethodPatch, templatePath, `{"name":" ","subject":"Rejected subject"}`, http.StatusBadRequest, apierror.InvalidArgument, "INVALID_INPUT", "name")

	var createdLabel, updatedLabel, removedLabel mailPluginData[label]
	request(owner, http.MethodPost, labels, `{"name":" Priority ","color":"blue"}`, http.StatusCreated, &createdLabel)
	originalLabel := createdLabel.Data
	if originalLabel.ID == "" || originalLabel.Name != "Priority" || originalLabel.Color != "blue" || originalLabel.CreatedAt == "" || originalLabel.UpdatedAt == "" {
		t.Fatal("label creation returned unexpected fields")
	}
	labelPath := labels + "/" + url.PathEscape(originalLabel.ID)
	request(owner, http.MethodPatch, labelPath, `{"color":"green"}`, http.StatusOK, &updatedLabel)
	wantLabel := updatedLabel.Data
	if wantLabel.ID != originalLabel.ID || wantLabel.Name != originalLabel.Name || wantLabel.Color != "green" || wantLabel.CreatedAt != originalLabel.CreatedAt || wantLabel.UpdatedAt == "" {
		t.Fatal("label patch returned unexpected fields")
	}
	assertError(owner, http.MethodPost, labels, `{"name":" Priority ","color":"pink"}`, http.StatusConflict, apierror.AlreadyExists, "MAIL_LABEL_ALREADY_EXISTS", "")
	assertError(owner, http.MethodPatch, labelPath, `{"name":"Rejected label name","color":"invalid-color"}`, http.StatusBadRequest, apierror.InvalidArgument, "INVALID_INPUT", "color")
	request(owner, http.MethodPost, labels, `{"name":"Temporary label","color":"slate"}`, http.StatusCreated, &removedLabel)
	if removedLabel.Data.ID == "" || removedLabel.Data.ID == wantLabel.ID {
		t.Fatal("temporary label did not receive its own ID")
	}
	assertError(owner, http.MethodPatch, labelPath, `{"name":"Temporary label","color":"red"}`, http.StatusConflict, apierror.AlreadyExists, "MAIL_LABEL_ALREADY_EXISTS", "")
	request(owner, http.MethodDelete, labels+"/"+url.PathEscape(removedLabel.Data.ID), "", http.StatusNoContent, nil)

	initialIdentities := readMailPreferenceList[identity](t, request, owner, identities)
	if len(initialIdentities) != 1 {
		t.Fatalf("connected mailbox has %d identities, want 1", len(initialIdentities))
	}
	initialIdentity := initialIdentities[0]
	if initialIdentity.ID == "" || initialIdentity.AccountID != accountID || initialIdentity.Address != address || initialIdentity.DisplayName == nil || *initialIdentity.DisplayName != initial || !initialIdentity.IsPrimary || !initialIdentity.CanSend {
		t.Fatal("offline provider did not initialize the expected sending identity")
	}
	identityPath := identities + "/" + url.PathEscape(initialIdentity.ID)
	var clearedIdentity, updatedIdentity mailPluginData[identity]
	request(owner, http.MethodPatch, identityPath, `{"displayName":null}`, http.StatusOK, &clearedIdentity)
	wantIdentity := initialIdentity
	wantIdentity.DisplayName = nil
	if !reflect.DeepEqual(clearedIdentity.Data, wantIdentity) {
		t.Fatal("identity patch did not clear the display name")
	}
	const displayName = "Mail Preferences Sender"
	request(owner, http.MethodPatch, identityPath, fmt.Sprintf(`{"displayName":%q}`, displayName), http.StatusOK, &updatedIdentity)
	updatedName := displayName
	wantIdentity.DisplayName = &updatedName
	if !reflect.DeepEqual(updatedIdentity.Data, wantIdentity) {
		t.Fatal("identity patch did not update only the display name")
	}

	var firstSignature, secondSignature, updatedSignature mailPluginData[signature]
	request(owner, http.MethodPost, signatures, `{"name":"First","text":"First signature","isDefault":true}`, http.StatusCreated, &firstSignature)
	request(owner, http.MethodPost, signatures, `{"name":"Second","text":"Second signature","html":"<p>Second signature</p>"}`, http.StatusCreated, &secondSignature)
	first, second := firstSignature.Data, secondSignature.Data
	if first.ID == "" || first.AccountID != accountID || first.Name != "First" || first.Text != "First signature" || !first.IsDefault || first.CreatedAt == "" || first.UpdatedAt == "" ||
		second.ID == "" || second.ID == first.ID || second.AccountID != accountID || second.Name != "Second" || second.Text != "Second signature" || second.HTML == nil || *second.HTML != "<p>Second signature</p>" || second.IsDefault || second.CreatedAt == "" || second.UpdatedAt == "" {
		t.Fatal("signature creation returned unexpected fields")
	}
	firstPath := signatures + "/" + url.PathEscape(first.ID)
	secondPath := signatures + "/" + url.PathEscape(second.ID)
	request(owner, http.MethodPatch, secondPath, `{"html":"<p>Updated signature</p>","isDefault":true}`, http.StatusOK, &updatedSignature)
	promoted := updatedSignature.Data
	if promoted.ID != second.ID || promoted.AccountID != accountID || promoted.Name != second.Name || promoted.Text != second.Text || promoted.HTML == nil || *promoted.HTML != "<p>Updated signature</p>" || !promoted.IsDefault || promoted.CreatedAt != second.CreatedAt || promoted.UpdatedAt == "" {
		t.Fatal("signature patch did not promote the second signature and update its HTML")
	}
	signaturesBefore := readMailPreferenceList[signature](t, request, owner, signatures)
	if len(signaturesBefore) != 2 || signaturesBefore[0].ID != first.ID || signaturesBefore[0].IsDefault || !reflect.DeepEqual(signaturesBefore[1], promoted) {
		t.Fatal("mailbox did not retain exactly one default signature after promotion")
	}

	// The write first clears the old default, then hits the unique account/name constraint.
	assertError(owner, http.MethodPatch, firstPath, `{"name":"Second","text":"Rejected signature","isDefault":true}`, http.StatusInternalServerError, apierror.Internal, "INTERNAL_ERROR", "")
	if got := readMailPreferenceList[signature](t, request, owner, signatures); !reflect.DeepEqual(got, signaturesBefore) {
		t.Fatal("failed signature update did not roll back the default and signature fields")
	}

	assertIsolation := func() {
		t.Helper()
		if len(readMailPreferenceList[template](t, request, peer, templates)) != 0 || len(readMailPreferenceList[label](t, request, peer, labels)) != 0 {
			t.Fatal("peer could list the owner's preferences")
		}
		assertError(peer, http.MethodPatch, templatePath, `{"subject":"Peer override"}`, http.StatusNotFound, apierror.NotFoundStatus, "MAIL_TEMPLATE_NOT_FOUND", "")
		assertError(peer, http.MethodDelete, templatePath, "", http.StatusNotFound, apierror.NotFoundStatus, "MAIL_TEMPLATE_NOT_FOUND", "")
		assertError(peer, http.MethodPatch, labelPath, `{"color":"red"}`, http.StatusNotFound, apierror.NotFoundStatus, "MAIL_LABEL_NOT_FOUND", "")
		assertError(peer, http.MethodDelete, labelPath, "", http.StatusNotFound, apierror.NotFoundStatus, "MAIL_LABEL_NOT_FOUND", "")
		assertError(peer, http.MethodGet, identities, "", http.StatusNotFound, apierror.NotFoundStatus, "MAIL_ACCOUNT_NOT_FOUND", "")
		assertError(peer, http.MethodPatch, identityPath, `{"displayName":"Peer override"}`, http.StatusNotFound, apierror.NotFoundStatus, "MAIL_ACCOUNT_NOT_FOUND", "")
		assertError(peer, http.MethodGet, signatures, "", http.StatusNotFound, apierror.NotFoundStatus, "MAIL_ACCOUNT_NOT_FOUND", "")
		assertError(peer, http.MethodPatch, secondPath, `{"isDefault":false}`, http.StatusNotFound, apierror.NotFoundStatus, "MAIL_ACCOUNT_NOT_FOUND", "")
		assertError(peer, http.MethodDelete, secondPath, "", http.StatusNotFound, apierror.NotFoundStatus, "MAIL_ACCOUNT_NOT_FOUND", "")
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
	owner = signIn(cfg.InitialAdmin.Username, password)
	peer = signIn(peerUsername, peerPassword)
	assertIsolation()

	if got := readMailPreferenceList[template](t, request, owner, templates); len(got) != 1 || got[0] != wantTemplate {
		t.Fatal("after restart, templates did not reflect the accepted update and deletion")
	}
	if got := readMailPreferenceList[label](t, request, owner, labels); len(got) != 1 || got[0] != wantLabel {
		t.Fatal("after restart, labels did not reflect the accepted update and deletion")
	}
	if got := readMailPreferenceList[identity](t, request, owner, identities); !reflect.DeepEqual(got, []identity{wantIdentity}) {
		t.Fatal("after restart, the sending identity update was missing")
	}
	if got := readMailPreferenceList[signature](t, request, owner, signatures); !reflect.DeepEqual(got, signaturesBefore) {
		t.Fatal("after restart, signatures did not reflect the accepted promotion and rejected update")
	}
	request(owner, http.MethodDelete, secondPath, "", http.StatusNoContent, nil)
	if got := readMailPreferenceList[signature](t, request, owner, signatures); len(got) != 1 || got[0].ID != first.ID || !got[0].IsDefault {
		t.Fatal("deleting the default signature did not promote the remaining signature")
	}
}

func readMailPreferenceList[T any](t *testing.T, request func(pluginSession, string, string, string, int, any) pluginSession, actor pluginSession, path string) []T {
	t.Helper()
	var reply struct {
		Data []T
		Meta struct{ Total *int }
	}
	request(actor, http.MethodGet, path, "", http.StatusOK, &reply)
	if reply.Data == nil || reply.Meta.Total == nil || *reply.Meta.Total != len(reply.Data) {
		t.Fatalf("GET %s returned an invalid list envelope", path)
	}
	return reply.Data
}
