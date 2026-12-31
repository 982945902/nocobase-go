package mail

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/mailtransport"
)

// PrepareIMAPIdle registers the mail jobs and returns the function that starts
// the mail runtime after the application's routes have been constructed.
func PrepareIMAPIdle(ctx context.Context, h *host.Host) (start func(context.Context) (func(), error), err error) {
	s, err := newService(h)
	if err != nil {
		return nil, err
	}
	return s.prepareIMAPIdle(ctx)
}

func (s *service) prepareIMAPIdle(ctx context.Context) (func(context.Context) (func(), error), error) {
	queue, err := s.registerJobs(ctx)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) (func(), error) {
		if queue != nil {
			if err := queue.executor.Setup(); err != nil {
				return nil, err
			}
		}
		return s.startIMAPIdle(ctx, queue), nil
	}, nil
}

func (s *service) startIMAPIdle(ctx context.Context, queue *mailQueue) func() {
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	workers.Go(func() { s.runIMAPIdle(ctx) })
	if queue != nil {
		workers.Go(func() { s.runOutbox(ctx, queue) })
		workers.Go(func() { s.runHousekeeping(ctx) })
		workers.Go(func() { s.runAccountRemovals(ctx) })
	}
	return func() {
		cancel()
		workers.Wait()
		if queue != nil {
			if err := queue.executor.Shutdown(); err != nil {
				slog.Error("Mail ordinary queue could not be shut down", "error", err)
			}
		}
	}
}

type inboxWatch struct {
	key  string
	stop context.CancelFunc
}

func (s *service) runIMAPIdle(ctx context.Context) {
	var workers sync.WaitGroup
	defer workers.Wait()
	watches := make(map[string]inboxWatch)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := s.reconcileIMAPIdle(ctx, watches, &workers); err != nil && ctx.Err() == nil {
			slog.Warn("Mail IMAP IDLE listeners could not be reconciled")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *service) reconcileIMAPIdle(ctx context.Context, watches map[string]inboxWatch, workers *sync.WaitGroup) error {
	rows, err := readRows(ctx, s.sql, `SELECT id,address,credential_reference,provider_name,sync_folder_ids FROM mail_accounts WHERE status='active' AND provider_type='imap-smtp'`)
	if err != nil {
		return err
	}
	var providers map[string]obj
	if len(rows) > 0 {
		providers, err = s.mergedProviders(ctx)
		if err != nil {
			return err
		}
	}
	desired := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		account := transportAccount(row)
		folders, err := storedStrings(row["sync_folder_ids"])
		entry := providers[text(row["provider_name"])]
		if err != nil || folders != nil && !slices.Contains(folders, "INBOX") || entry["type"] != "imap-smtp" || entry["enabled"] == false {
			continue
		}
		desired[account.ID] = struct{}{}
		key := hash(account.CredentialReference + "\x00" + encode(entry))
		if previous, exists := watches[account.ID]; exists {
			if previous.key == key {
				continue
			}
			previous.stop()
			delete(watches, account.ID)
		}
		client, err := s.transport(entry)
		if err != nil {
			slog.Warn("Mail IMAP IDLE provider configuration is invalid", "accountId", account.ID)
			continue
		}
		watchCtx, stop := context.WithCancel(ctx)
		watches[account.ID] = inboxWatch{key: key, stop: stop}
		workers.Go(func() { s.watchInbox(watchCtx, account, client) })
	}
	for id, watch := range watches {
		if _, keep := desired[id]; !keep {
			watch.stop()
			delete(watches, id)
		}
	}
	return nil
}

func (s *service) watchInbox(ctx context.Context, account mailtransport.Account, client *mailtransport.Client) {
	backoff := time.Second
	for ctx.Err() == nil {
		var connectedAt time.Time
		err := client.WatchInbox(ctx, account, func() {
			if connectedAt.IsZero() {
				connectedAt = time.Now()
			}
			notifyCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if err := s.requestPushSync(notifyCtx, account.ID); err != nil && ctx.Err() == nil {
				slog.Warn("Mail IMAP IDLE could not schedule synchronization", "accountId", account.ID)
			}
		})
		if ctx.Err() != nil || errors.Is(err, mailtransport.ErrUnsupported) {
			return
		}
		if !connectedAt.IsZero() && time.Since(connectedAt) >= time.Minute {
			backoff = time.Second
		}
		delay := backoff
		if errors.Is(err, mailtransport.ErrCredentials) {
			delay = 15 * time.Minute
		} else {
			backoff = min(backoff*2, time.Minute)
		}
		slog.Warn("Mail IMAP IDLE listener disconnected", "accountId", account.ID, "retryIn", delay)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
