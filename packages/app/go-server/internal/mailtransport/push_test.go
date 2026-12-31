package mailtransport

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestGmailPushWatchLifecycle(t *testing.T) {
	expiration := time.Now().Add(72 * time.Hour).Truncate(time.Millisecond)
	calls := make(chan string, 4)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls <- r.Method + " " + r.URL.Path
		if r.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("OAuth credential missing")
		}
		if r.URL.Path == "/gmail/v1/users/me/watch" {
			var body struct {
				TopicName           string   `json:"topicName"`
				LabelIDs            []string `json:"labelIds"`
				LabelFilterBehavior string   `json:"labelFilterBehavior"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.TopicName != "projects/test/topics/mail" || !slices.Equal(body.LabelIDs, []string{"INBOX"}) || body.LabelFilterBehavior != "include" {
				t.Errorf("incorrect watch configuration: %+v (%v)", body, err)
			}
			fmt.Fprintf(w, `{"expiration":%q,"historyId":"10"}`, fmt.Sprint(expiration.UnixMilli()))
		}
	}))
	defer server.Close()
	client, err := New(Config{Provider: "gmail", OAuth: OAuthConfig{APIBaseURL: server.URL + "/gmail/v1", HTTPClient: server.Client()}, PushTopicName: "projects/test/topics/mail", PushLabelIDs: []string{"INBOX"}}, func(context.Context, Account) (Credential, error) {
		return Credential{AccessToken: "fixture"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", testAccount.Address} {
		watch, err := client.UpsertPushSubscription(t.Context(), testAccount, PushSubscriptionInput{ProviderSubscriptionID: id})
		if err != nil || watch.ProviderSubscriptionID != testAccount.Address || !watch.ExpiresAt.Equal(expiration) || time.Until(watch.RenewAfter) < 23*time.Hour || time.Until(watch.RenewAfter) > 24*time.Hour {
			t.Fatalf("wrong watch: %+v (%v)", watch, err)
		}
		if got := <-calls; got != "POST /gmail/v1/users/me/watch" {
			t.Fatalf("watch request: %s", got)
		}
	}
	if err := client.DeletePushSubscription(t.Context(), testAccount, testAccount.Address); err != nil {
		t.Fatal(err)
	}
	if got := <-calls; got != "POST /gmail/v1/users/me/stop" {
		t.Fatalf("stop request: %s", got)
	}
}

func TestIMAPIdleWakesOnInboxGrowth(t *testing.T) {
	for _, supported := range []bool{true, false} {
		t.Run(fmt.Sprint(supported), func(t *testing.T) {
			client, done := protocolClient(t, func(conn net.Conn) error {
				reader := bufio.NewReader(conn)
				caps := "IMAP4rev1"
				if supported {
					caps += " IDLE"
				}
				if _, err := fmt.Fprintf(conn, "* OK [CAPABILITY %s] ready\r\n", caps); err != nil {
					return err
				}
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return err
					}
					fields := strings.Fields(line)
					switch fields[1] {
					case "LOGIN":
						_, err = fmt.Fprintf(conn, "%s OK [CAPABILITY %s] logged in\r\n", fields[0], caps)
					case "EXAMINE":
						if !supported || strings.Trim(fields[2], `"`) != "INBOX" {
							return fmt.Errorf("unexpected mailbox selection: %q", line)
						}
						_, err = fmt.Fprintf(conn, "* 2 EXISTS\r\n* OK [UIDVALIDITY 1] valid\r\n%s OK [READ-ONLY] selected\r\n", fields[0])
					case "IDLE":
						_, err = io.WriteString(conn, "+ idling\r\n* 2 EXISTS\r\n* 1 EXPUNGE\r\n* 2 EXISTS\r\n")
					default:
						return fmt.Errorf("unexpected IMAP command: %q", line)
					}
					if err != nil {
						return err
					}
				}
			})
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			calls := 0
			err := client.WatchInbox(ctx, testAccount, func() {
				calls++
				if calls == 2 {
					cancel()
				}
			})
			if supported && (!errors.Is(err, context.Canceled) || calls != 2) {
				t.Fatalf("IDLE missed an INBOX update: %d notifications (%v)", calls, err)
			}
			if !supported && (!errors.Is(err, ErrUnsupported) || calls != 0) {
				t.Fatalf("IDLE used a server lacking capability: %d notifications (%v)", calls, err)
			}
			if err := <-done; !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
				t.Fatalf("IMAP peer did not close cleanly: %v", err)
			}
		})
	}
}
