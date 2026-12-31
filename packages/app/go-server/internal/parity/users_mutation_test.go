package parity

import (
	"crypto/rand"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPostgresUsersMutationParity(t *testing.T) {
	original, candidate, password := postgresMutationPair(t)
	runSessionMutationParity(t, func(t *testing.T, originalSide bool) map[string]record {
		admin := candidate
		if originalSide {
			admin = original
		}
		guest := newTestApp(t, admin.url)
		out := map[string]record{}
		call := func(t *testing.T, client testApp, step, method, path string, input record, key string, status int) record {
			t.Helper()
			return mutationRequest(t, client, step, method, path, input, key, "", status)
		}
		key := func() string { return fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()) }
		login := call(t, admin, "admin sign-in", "POST", "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", 200)
		adminID := mutationString(t, mutationObject(t, login, "user"), "id")
		const prefs = "users/me/preferences"
		const invites = "users/invitations"
		const email = "user-invited@example.test"
		secret := rand.Text()
		t.Run("password and lifecycle receipts", func(t *testing.T) {
			op := key()
			payload := record{"name": "User Receipt", "email": "user-receipt@example.test", "password": secret}
			created := call(t, admin, "create", "POST", "users", payload, op, 201)
			if !reflect.DeepEqual(created, call(t, admin, "create replay", "POST", "users", payload, op, 201)) {
				t.Fatal("create receipt changed")
			}
			payload["password"] = rand.Text()
			conflict := call(t, admin, "same-length password conflict", "POST", "users", payload, op, 409)
			out["conflict"] = mutationObject(t, conflict, "error")
			path := "users/" + mutationString(t, mutationObject(t, created, "data"), "id")
			for _, action := range []string{"disable", "enable", "resetPassword", "revokeSessions"} {
				var input record
				status := 200
				if action == "resetPassword" {
					input = record{"password": rand.Text()}
					status = 204
				} else if action == "revokeSessions" {
					status = 204
				}
				op = key()
				first := call(t, admin, action, "POST", path+"/"+action, input, op, status)
				if !reflect.DeepEqual(first, call(t, admin, action+" replay", "POST", path+"/"+action, input, op, status)) {
					t.Fatalf("%s receipt changed", action)
				}
				if status == 200 {
					user := mutationObject(t, first, "data")
					if (user["disabledAt"] != nil) != (action == "disable") {
						t.Fatalf("wrong status after %s", action)
					}
				}
			}
		})
		t.Run("preference isolation", func(t *testing.T) {
			out["prefs set"] = call(t, admin, "save preference", "PUT", prefs+"/users.test", record{"value": record{"visible": true}, "expectedUserId": adminID}, "", 200)
			errBody := call(t, admin, "wrong identity", "PUT", prefs+"/users.test", record{"value": false, "expectedUserId": "previous-account"}, "", 409)
			if mutationObject(t, errBody, "error")["reason"] != "USER_PREFERENCE_IDENTITY_CHANGED" {
				t.Fatal("wrong identity not rejected")
			}
			many := call(t, admin, "save multiple preferences", "PATCH", prefs, record{"users.second": []any{1, "one"}}, "", 200)
			if !reflect.DeepEqual(mutationObject(t, many, "data")["users.test"], record{"visible": true}) {
				t.Fatal("wrong-owner update escaped")
			}
			out["prefs update"] = many
			call(t, admin, "delete preference", "DELETE", prefs+"/users.test", nil, "", 204)
			after := call(t, admin, "get preferences", "GET", prefs, nil, "", 200)
			out["prefs after delete"] = after
			if _, exists := mutationObject(t, after, "data")["users.test"]; exists {
				t.Fatal("preference survived removal")
			}
		})
		t.Run("invitation rotation and claim", func(t *testing.T) {
			batch := call(t, admin, "invite", "POST", invites, record{"emails": []string{email, strings.ToUpper(email)}, "locale": "en-US"}, "", 201)
			rows, ok := batch["data"].([]any)
			if !ok || len(rows) != 1 {
				t.Fatal("invitation deduplication failed")
			}
			row := rows[0].(record)
			id := mutationString(t, row, "invitationId")
			token := func(item record) string {
				t.Helper()
				u, err := url.Parse(mutationString(t, item, "inviteUrl"))
				if err != nil || !strings.HasPrefix(u.Path, "/main/invite/") || item["emailSent"] != false {
					t.Fatal("unexpected invitation delivery")
				}
				return strings.TrimPrefix(u.Path, "/main/invite/")
			}
			old := token(row)
			lookup := func(value string, status int) record {
				t.Helper()
				return call(t, guest, "lookup invitation", "POST", invites+"/lookup", record{"token": value}, "", status)
			}
			if mutationObject(t, lookup(old, 200), "data")["locale"] != "en-US" {
				t.Fatal("missing locale")
			}
			rotated := call(t, admin, "rotate invitation", "POST", invites+"/"+id+"/resend?sendEmail=false", nil, "", 200)
			next := token(mutationObject(t, rotated, "data"))
			if old == next || mutationObject(t, lookup(old, 400), "error")["reason"] != "INVITATION_NOT_FOUND" {
				t.Fatal("old invitation still usable")
			}
			accepted := call(t, guest, "claim invitation", "POST", invites+"/accept", record{"token": next, "name": "Invited Person", "password": secret}, "", 200)
			if mutationObject(t, accepted, "data")["existingAccount"] != false || mutationObject(t, lookup(next, 400), "error")["reason"] != "INVITATION_ACCEPTED" {
				t.Fatal("bad invitation state")
			}
			out["accepted"] = accepted
			call(t, guest, "invited user sign-in", "POST", "auth/sign-in/email", record{"email": email, "password": secret}, "", 200)
			settings := call(t, guest, "invited preferences", "GET", prefs, nil, "", 200)
			out["invited preferences"] = settings
			if mutationObject(t, settings, "data")["i18n.locale"] != "en-US" {
				t.Fatal("invited user's language not persisted")
			}
			pending := call(t, admin, "list pending", "GET", invites, nil, "", 200)
			out["pending"] = pending
			if mutationObject(t, pending, "meta")["total"] != float64(0) {
				t.Fatal("accepted invitation still pending")
			}
		})
		return out
	})
}
