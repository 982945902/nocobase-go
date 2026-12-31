package mail

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"nocobase.local/server/internal/mailtransport"
)

const pushLeaseDuration = 90 * time.Second

func (s *service) maintainPushSubscriptions(ctx context.Context) (obj, error) {
	settings, err := s.runtimeSettings(ctx)
	if err != nil {
		return nil, err
	}
	base := text(settings["pushWebhookUrl"]["value"])
	secret := text(settings["pushWebhookSecret"]["value"])
	if settings["pushEnabled"]["value"] == false || base == "" || secret == "" {
		return obj{"maintained": 0}, nil
	}
	providers, err := s.mergedProviders(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := readRows(ctx, s.sql, `SELECT a.id,a.address,a.credential_reference,a.provider_type,a.provider_name,p.configuration_fingerprint,p.renew_after,p.expires_at,p.provider_subscription_id
		FROM mail_accounts a LEFT JOIN mail_push_subscriptions p ON p.account_id=a.id
		WHERE a.status='active' AND a.provider_type IN ('gmail','microsoft') ORDER BY p.renew_after,a.id`)
	if err != nil {
		return nil, err
	}
	maintained := 0
	var failures error
	for _, row := range rows {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		typ, name := text(row["provider_type"]), text(row["provider_name"])
		entry := providers[name]
		if entry["type"] != typ || entry["enabled"] == false || typ == "gmail" && strings.TrimSpace(text(entry["pushTopicName"])) == "" {
			continue
		}
		notification := strings.TrimSuffix(base, "/") + "/" + url.PathEscape(typ) + "/" + url.PathEscape(name) + "/" + url.PathEscape(secret)
		fingerprint := hash(notification + "\x00" + secret)
		if pushCurrent(row, fingerprint) {
			continue
		}
		client, err := s.transport(entry)
		if err == nil {
			var updated bool
			updated, err = s.maintainPushSubscription(ctx, transportAccount(row), client, notification, secret, fingerprint)
			if updated {
				maintained++
			}
		}
		if err != nil {
			slog.Warn("Mail push subscription maintenance failed", "accountId", row["id"], "provider", typ)
			failures = errors.Join(failures, err)
		}
	}
	return obj{"maintained": maintained}, failures
}

func pushCurrent(row obj, fingerprint string) bool {
	if text(row["provider_subscription_id"]) == "" || text(row["configuration_fingerprint"]) != fingerprint {
		return false
	}
	renew, _ := time.Parse(time.RFC3339Nano, text(row["renew_after"]))
	expires, _ := time.Parse(time.RFC3339Nano, text(row["expires_at"]))
	stamp := time.Now()
	return stamp.Before(renew) && stamp.Before(expires)
}

// Both maintenance and account removal use this lease before contacting a provider.
func (s *service) claimPushLease(ctx context.Context, account mailtransport.Account, status string) (obj, string, error) {
	stamp := now()
	_, err := s.sql.ExecContext(ctx, upsertSQL(s.mysql, `INSERT INTO mail_push_subscriptions (account_id,provider_type,provider_name,updated_at)
		SELECT id,provider_type,provider_name,? FROM mail_accounts WHERE id=? AND credential_reference=? AND status=? ON CONFLICT (account_id) DO NOTHING`), stamp, account.ID, account.CredentialReference, status)
	if err != nil {
		return nil, "", err
	}
	lease := newID()
	result, err := s.sql.ExecContext(ctx, `UPDATE mail_push_subscriptions SET lease_token=?,lease_expires_at=?,updated_at=? WHERE account_id=?
		AND (lease_token IS NULL OR lease_expires_at<=?) AND EXISTS (SELECT 1 FROM mail_accounts WHERE id=? AND credential_reference=? AND status=?)`,
		lease, future(pushLeaseDuration), stamp, account.ID, stamp, account.ID, account.CredentialReference, status)
	if err != nil {
		return nil, "", err
	}
	count, err := result.RowsAffected()
	if err != nil || count != 1 {
		return nil, "", err
	}
	row, err := readOne(ctx, s.sql, `SELECT * FROM mail_push_subscriptions WHERE account_id=? AND lease_token=?`, account.ID, lease)
	if err != nil || row == nil {
		s.releasePushLease(ctx, account.ID, lease)
		return nil, "", err
	}
	return row, lease, nil
}

func (s *service) releasePushLease(ctx context.Context, accountID, lease string) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if _, err := s.sql.ExecContext(cleanup, `UPDATE mail_push_subscriptions SET lease_token=NULL,lease_expires_at=NULL WHERE account_id=? AND lease_token=?`, accountID, lease); err != nil {
		slog.Warn("Mail push subscription lease could not be released", "accountId", accountID)
	}
}

func (s *service) maintainPushSubscription(ctx context.Context, account mailtransport.Account, client *mailtransport.Client, notification, secret, fingerprint string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	row, lease, err := s.claimPushLease(ctx, account, "active")
	if err != nil || lease == "" {
		return false, err
	}
	defer s.releasePushLease(ctx, account.ID, lease)
	if pushCurrent(row, fingerprint) {
		return false, nil
	}

	existing := text(row["provider_subscription_id"])
	if existing != "" && text(row["configuration_fingerprint"]) != fingerprint {
		if err := client.DeletePushSubscription(ctx, account, existing); err != nil {
			return false, err
		}
		cleared, err := s.sql.ExecContext(ctx, `UPDATE mail_push_subscriptions SET provider_subscription_id=NULL,configuration_fingerprint=NULL,renew_after=NULL,expires_at=NULL,updated_at=? WHERE account_id=? AND lease_token=? AND lease_expires_at>?`, now(), account.ID, lease, now())
		if err != nil {
			return false, err
		}
		count, err := cleared.RowsAffected()
		if err != nil || count != 1 {
			return false, err
		}
		existing = ""
	}
	subscription, err := client.UpsertPushSubscription(ctx, account, mailtransport.PushSubscriptionInput{
		NotificationURL: notification, ClientState: secret, ProviderSubscriptionID: existing,
	})
	if err != nil {
		return false, err
	}

	// Persist a watch created concurrently with removal so removal can revoke it.
	// Bound finalization independently from the provider request's deadline.
	finish, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer stop()
	result, err := s.sql.ExecContext(finish, `UPDATE mail_push_subscriptions SET provider_subscription_id=?,configuration_fingerprint=?,renew_after=?,expires_at=?,updated_at=?
		WHERE account_id=? AND lease_token=? AND lease_expires_at>?`,
		subscription.ProviderSubscriptionID, fingerprint, optionalTime(subscription.RenewAfter.UTC().Format(timestampLayout)), optionalTime(subscription.ExpiresAt.UTC().Format(timestampLayout)), now(), account.ID, lease, now())
	if err == nil {
		var count int64
		count, err = result.RowsAffected()
		if count != 1 && err == nil {
			err = errLeaseLost
		}
	}
	if err != nil {
		if existing != subscription.ProviderSubscriptionID {
			// Revoke a newly created watch only while this lease still owns the row
			// and the subscription was not saved by an ambiguous write outcome.
			current, readErr := readOne(finish, s.sql, `SELECT * FROM mail_push_subscriptions WHERE account_id=? AND lease_token=? AND lease_expires_at>?`, account.ID, lease, now())
			if readErr == nil && current != nil && current["provider_subscription_id"] != subscription.ProviderSubscriptionID {
				revokeErr := client.DeletePushSubscription(finish, account, subscription.ProviderSubscriptionID)
				if errors.Is(revokeErr, mailtransport.ErrCredentials) {
					current["provider_subscription_id"] = subscription.ProviderSubscriptionID
					revokeErr = s.revokeRemovingSubscription(finish, current, account)
				}
				return false, errors.Join(err, revokeErr)
			}
		}
		return false, err
	}
	if existing != "" && existing != subscription.ProviderSubscriptionID {
		if err := client.DeletePushSubscription(finish, account, existing); err != nil {
			return true, err
		}
	}
	return true, nil
}

func (s *service) revokeRemovingSubscription(ctx context.Context, row obj, account mailtransport.Account) error {
	id := text(row["provider_subscription_id"])
	if id == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	providers, err := s.mergedProviders(ctx)
	if err != nil {
		return err
	}
	entry := providers[text(row["provider_name"])]
	if entry["type"] != row["provider_type"] {
		return mailtransport.ErrUnsupported
	}
	client, err := s.transportWithCredentials(entry, func(ctx context.Context, account mailtransport.Account) (mailtransport.Credential, error) {
		return s.accountCredential(ctx, account, "removing")
	}, nil)
	if err != nil {
		return err
	}
	return client.DeletePushSubscription(ctx, account, id)
}

func (s *service) requestPushSync(ctx context.Context, accountID string) error {
	return s.persistPushSync(ctx, s.sql, accountID)
}

func (s *service) persistPushSync(ctx context.Context, c sqlWriter, accountID string) error {
	if s.oracle {
		token, stamp := newID(), now()
		_, err := c.ExecContext(ctx, `INSERT INTO mail_push_pending (account_id,request_token,requested_at)
			SELECT id,?,? FROM mail_accounts WHERE id=? AND status='active'`, token, stamp, accountID)
		if oracleError(err, 1) {
			_, err = c.ExecContext(ctx, `UPDATE mail_push_pending SET request_token=?,requested_at=? WHERE account_id=?
				AND EXISTS (SELECT 1 FROM mail_accounts a WHERE a.id=mail_push_pending.account_id AND a.status='active')`, token, stamp, accountID)
		}
		return err
	}
	_, err := c.ExecContext(ctx, upsertSQL(s.mysql, `INSERT INTO mail_push_pending (account_id,request_token,requested_at)
		SELECT id,?,? FROM mail_accounts WHERE id=? AND status='active' ON CONFLICT (account_id) DO UPDATE SET request_token=excluded.request_token,requested_at=excluded.requested_at`), newID(), now(), accountID)
	return err
}
