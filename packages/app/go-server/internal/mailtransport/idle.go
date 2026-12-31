package mailtransport

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// WatchInbox watches a dedicated, read-only INBOX until the context or connection ends.
// It calls notify after connecting and when the mailbox gains messages.
func (c *Client) WatchInbox(ctx context.Context, account Account, notify func()) error {
	if c.config.Provider != "imap-smtp" {
		return ErrUnsupported
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	setup := time.AfterFunc(ioTimeout, cancel)
	defer setup.Stop()
	credential, err := c.credential(ctx, account)
	if err != nil {
		return err
	}

	notices := make(chan struct{}, 1)
	var messageCount atomic.Uint32
	handler := &imapclient.UnilateralDataHandler{
		Mailbox: func(data *imapclient.UnilateralDataMailbox) {
			if data.NumMessages != nil && messageCount.Swap(*data.NumMessages) < *data.NumMessages {
				select {
				case notices <- struct{}{}:
				default:
				}
			}
		},
		Expunge: func(uint32) {
			for count := messageCount.Load(); count > 0; count = messageCount.Load() {
				if messageCount.CompareAndSwap(count, count-1) {
					break
				}
			}
		},
	}
	conn, stop, err := c.connectIMAP(ctx, credential, handler, 0)
	if err != nil {
		return err
	}
	defer stop()
	caps := conn.Caps()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !caps.Has(imap.CapIdle) && !caps.Has(imap.CapIMAP4rev2) {
		return ErrUnsupported
	}
	mailbox, err := conn.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return protocolError(ctx, "IMAP IDLE", err)
	}
	messageCount.Store(mailbox.NumMessages)
	idle, err := conn.Idle()
	if err != nil {
		return protocolError(ctx, "IMAP IDLE", err)
	}
	defer func() {
		stop()
		_ = idle.Close()
	}()
	setup.Stop()
	if err := ctx.Err(); err != nil {
		return err
	}
	notify()
	ended := make(chan error, 1)
	go func() { ended <- idle.Wait() }()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-ended:
			return protocolError(ctx, "IMAP IDLE", err)
		case <-notices:
			notify()
		}
	}
}
