package mailtransport

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type PushSubscriptionInput struct {
	NotificationURL        string
	ClientState            string
	ProviderSubscriptionID string
}

type PushSubscription struct {
	ProviderSubscriptionID string
	RenewAfter             time.Time
	ExpiresAt              time.Time
}

func (c *Client) UpsertPushSubscription(ctx context.Context, account Account, input PushSubscriptionInput) (PushSubscription, error) {
	switch c.config.Provider {
	case "gmail":
		if strings.TrimSpace(c.config.PushTopicName) == "" {
			return PushSubscription{}, ErrUnsupported
		}
	case "microsoft":
	default:
		return PushSubscription{}, ErrUnsupported
	}
	token, err := c.access(ctx, account)
	if err != nil {
		return PushSubscription{}, err
	}
	if c.config.Provider == "gmail" {
		return c.gmailWatch(ctx, account, token)
	}
	return c.graphSubscribe(ctx, token, input)
}

func (c *Client) gmailWatch(ctx context.Context, account Account, token string) (PushSubscription, error) {
	body := map[string]any{"topicName": c.config.PushTopicName}
	if len(c.config.PushLabelIDs) > 0 {
		body["labelIds"] = c.config.PushLabelIDs
		body["labelFilterBehavior"] = "include"
	}
	var response struct {
		Expiration json.Number `json:"expiration"`
	}
	if err := c.apiJSON(ctx, token, http.MethodPost, "/users/me/watch", body, &response); err != nil {
		return PushSubscription{}, err
	}
	milliseconds, err := strconv.ParseInt(string(response.Expiration), 10, 64)
	now := time.Now()
	expires := time.UnixMilli(milliseconds)
	if err != nil || !expires.After(now) || expires.Year() > 9999 || account.Address == "" {
		return PushSubscription{}, errors.New("Gmail returned an invalid push watch")
	}
	renew := expires.Add(-time.Hour)
	if tomorrow := now.Add(24 * time.Hour); tomorrow.Before(renew) {
		renew = tomorrow
	}
	return PushSubscription{ProviderSubscriptionID: account.Address, RenewAfter: renew, ExpiresAt: expires}, nil
}

func (c *Client) graphSubscribe(ctx context.Context, token string, input PushSubscriptionInput) (PushSubscription, error) {
	expiration := time.Now().UTC().Add(48 * time.Hour).Format(time.RFC3339Nano)
	var response struct {
		ID                 string `json:"id"`
		ExpirationDateTime string `json:"expirationDateTime"`
	}
	id := input.ProviderSubscriptionID
	var err error
	if id != "" {
		err = c.apiJSON(ctx, token, http.MethodPatch, "/subscriptions/"+url.PathEscape(id), map[string]string{"expirationDateTime": expiration}, &response)
	}
	if id == "" || subscriptionGone(err) {
		id = ""
		err = c.apiJSON(ctx, token, http.MethodPost, "/subscriptions", map[string]string{
			"changeType": "created,updated,deleted", "notificationUrl": input.NotificationURL,
			"resource": "me/messages", "expirationDateTime": expiration, "clientState": input.ClientState,
			"latestSupportedTlsVersion": "v1_2",
		}, &response)
	}
	if err != nil {
		return PushSubscription{}, err
	}
	if response.ID != "" {
		id = response.ID
	}
	if response.ExpirationDateTime != "" {
		expiration = response.ExpirationDateTime
	}
	expires, err := time.Parse(time.RFC3339Nano, expiration)
	if id == "" || err != nil || !expires.After(time.Now()) {
		return PushSubscription{}, errors.New("Microsoft Graph returned an invalid push subscription")
	}
	return PushSubscription{ProviderSubscriptionID: id, RenewAfter: expires.Add(-12 * time.Hour), ExpiresAt: expires}, nil
}

func (c *Client) DeletePushSubscription(ctx context.Context, account Account, id string) error {
	method, path := http.MethodDelete, "/subscriptions/"+url.PathEscape(id)
	switch c.config.Provider {
	case "gmail":
		method, path = http.MethodPost, "/users/me/stop"
	case "microsoft":
		if id == "" {
			return errors.New("Microsoft Graph subscription ID is required")
		}
	default:
		return ErrUnsupported
	}
	token, err := c.access(ctx, account)
	if err != nil {
		return err
	}
	err = c.apiJSON(ctx, token, method, path, nil, nil)
	if c.config.Provider == "microsoft" && subscriptionGone(err) {
		return nil
	}
	return err
}

func subscriptionGone(err error) bool {
	var response *providerHTTPError
	return errors.As(err, &response) && (response.code == http.StatusNotFound || response.code == http.StatusGone)
}
