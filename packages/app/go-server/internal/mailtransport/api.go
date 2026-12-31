package mailtransport

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-smtp"
)

func (c *Client) ListFolders(ctx context.Context, account Account) ([]Folder, error) {
	if c.provider != nil {
		return c.providerListFolders(ctx, account)
	}
	if c.config.Provider == "imap-smtp" {
		return c.imapListFolders(ctx, account)
	}
	return c.apiFolders(ctx, account)
}

func (c *Client) ListMessages(ctx context.Context, account Account, options ListOptions) (Page, error) {
	if c.provider != nil {
		return c.providerListMessages(ctx, account, options)
	}
	if c.config.Provider == "imap-smtp" {
		return c.imapList(ctx, account, options, false)
	}
	return c.apiList(ctx, account, options, false)
}

func (c *Client) ListChanges(ctx context.Context, account Account, options ListOptions) (Page, error) {
	if c.provider != nil {
		return c.providerListChanges(ctx, account, options)
	}
	if c.config.Provider == "imap-smtp" {
		return c.imapList(ctx, account, options, true)
	}
	return c.apiList(ctx, account, options, true)
}

func (c *Client) GetMessage(ctx context.Context, account Account, id string) (Message, error) {
	if c.provider != nil {
		var message Message
		err := c.invokeProvider(ctx, "getMessage", account, map[string]string{"providerMessageId": id}, &message)
		return message, err
	}
	if c.config.Provider == "imap-smtp" {
		result, _, err := c.imapGet(ctx, account, id, false)
		return result, err
	}
	return c.apiMessage(ctx, account, id)
}

func (c *Client) GetOriginal(ctx context.Context, account Account, id string) ([]byte, error) {
	if c.provider != nil {
		return nil, ErrUnsupported
	}
	if c.config.Provider == "imap-smtp" {
		_, raw, err := c.imapGet(ctx, account, id, true)
		return raw, err
	}
	return c.apiOriginal(ctx, account, id)
}

func (c *Client) GetAttachment(ctx context.Context, account Account, id, attachmentID string) (Attachment, error) {
	if c.provider != nil {
		return c.providerAttachment(ctx, account, id, attachmentID)
	}
	if c.config.Provider == "imap-smtp" {
		return c.imapAttachment(ctx, account, id, attachmentID)
	}
	return c.apiAttachment(ctx, account, id, attachmentID)
}

func (c *Client) SetRead(ctx context.Context, account Account, id string, value bool) error {
	if c.provider != nil {
		return c.providerSetFlag(ctx, account, "setRead", id, value)
	}
	if c.config.Provider == "imap-smtp" {
		return c.imapFlag(ctx, account, id, imap.FlagSeen, value)
	}
	return c.apiFlag(ctx, account, id, "read", value)
}

func (c *Client) SetStarred(ctx context.Context, account Account, id string, value bool) error {
	if c.provider != nil {
		return c.providerSetFlag(ctx, account, "setStarred", id, value)
	}
	if c.config.Provider == "imap-smtp" {
		return c.imapFlag(ctx, account, id, imap.FlagFlagged, value)
	}
	return c.apiFlag(ctx, account, id, "starred", value)
}

func (c *Client) Move(ctx context.Context, account Account, id, destination string) (string, error) {
	if c.provider != nil {
		return "", ErrUnsupported
	}
	if destination == "" {
		return "", ErrNotFound
	}
	if c.config.Provider == "imap-smtp" {
		return c.imapMove(ctx, account, id, destination)
	}
	return c.apiMove(ctx, account, id, destination)
}

func (c *Client) Delete(ctx context.Context, account Account, id string, permanently bool) error {
	if c.provider != nil {
		return ErrUnsupported
	}
	if c.config.Provider == "imap-smtp" {
		return c.imapDelete(ctx, account, id, permanently)
	}
	return c.apiDelete(ctx, account, id, permanently)
}

func (c *Client) Send(ctx context.Context, account Account, input Submission) (SendResult, error) {
	if err := validateSubmission(input); err != nil {
		return SendResult{Status: "failed"}, err
	}
	if len(input.To)+len(input.CC)+len(input.BCC) == 0 {
		return SendResult{Status: "failed"}, errors.New("mail submission requires a recipient")
	}
	if c.provider != nil {
		return c.providerSend(ctx, account, input)
	}
	if c.config.Provider == "imap-smtp" {
		return c.smtpSend(ctx, account, input)
	}
	return c.apiSend(ctx, account, input)
}

func (c *Client) SaveDraft(ctx context.Context, account Account, input Submission) (Message, error) {
	return c.UpdateDraft(ctx, account, "", input)
}

func (c *Client) UpdateDraft(ctx context.Context, account Account, id string, input Submission) (Message, error) {
	if c.provider != nil {
		return Message{}, ErrUnsupported
	}
	if err := validateSubmission(input); err != nil {
		return Message{}, err
	}
	if c.config.Provider == "imap-smtp" {
		return c.imapSaveDraft(ctx, account, id, input)
	}
	return c.apiSaveDraft(ctx, account, id, input)
}

func (c *Client) smtpSend(ctx context.Context, account Account, input Submission) (SendResult, error) {
	result := SendResult{Status: "failed"}
	if !strings.EqualFold(account.Address, input.Identity.Address) {
		return result, ErrCredentials
	}
	credential, err := c.credential(ctx, account)
	if err != nil {
		return result, err
	}
	raw, messageID, err := compose(input, false)
	if err != nil {
		return result, err
	}
	input.InternetMessageID = messageID
	var sentCopy []byte
	if c.config.SentCopyMode == "client" {
		sentCopy = raw
		if len(input.BCC) != 0 {
			// All attachment streams can be opened independently per the submission contract.
			sentCopy, _, err = compose(input, true)
			if err != nil {
				return result, err
			}
		}
	}
	conn, closeConn, err := c.openSMTP(ctx, credential)
	if err != nil {
		return result, err
	}
	defer closeConn()
	if err := conn.Mail(input.Identity.Address, nil); err != nil {
		return result, protocolError(ctx, "SMTP", err)
	}
	accepted, rejected := 0, 0
	seen := make(map[string]bool)
	for _, list := range [][]Address{input.To, input.CC, input.BCC} {
		for _, recipient := range list {
			if seen[recipient.Address] {
				continue
			}
			seen[recipient.Address] = true
			if err := conn.Rcpt(recipient.Address, nil); err != nil {
				var response *smtp.SMTPError
				if !errors.As(err, &response) || response.Code == 421 {
					return result, protocolError(ctx, "SMTP", err)
				}
				rejected++
			} else {
				accepted++
			}
		}
	}
	if accepted == 0 {
		return result, errors.New("SMTP rejected every recipient")
	}
	if rejected > 0 {
		result.RecipientError = fmt.Errorf("SMTP rejected %d recipient(s)", rejected)
	}
	data, err := conn.Data()
	if err != nil {
		return result, protocolError(ctx, "SMTP", err)
	}
	if _, err := data.Write(raw); err != nil {
		return result, protocolError(ctx, "SMTP", err)
	}
	if err := data.Close(); err != nil {
		var response *smtp.SMTPError
		if !errors.As(err, &response) {
			result.Status = "submission_unknown"
		}
		return result, protocolError(ctx, "SMTP", err)
	}
	closeConn()
	result.Status = "accepted"
	result.InternetMessageID = messageID
	result.ProviderMessageID = messageID
	if sentCopy != nil || input.DraftProviderMessageID != "" || input.DraftProviderDraftID != "" {
		conn, closeIMAP, err := c.openIMAP(ctx, credential)
		if err != nil {
			result.SentCopyError = err
			return result, nil
		}
		defer closeIMAP()
		if sentCopy != nil {
			sent, err := c.specialFolder(conn, "sent")
			if err == nil {
				_, err = imapAppend(conn, sent, sentCopy, messageID, imap.FlagSeen)
			}
			result.SentCopyError = protocolError(ctx, "IMAP", err)
		}
		id := input.DraftProviderDraftID
		if id == "" {
			id = input.DraftProviderMessageID
		}
		if id != "" {
			locator, err := parseLocator(id)
			if err == nil {
				err = deleteIMAPCopy(conn, locator)
			}
			if result.SentCopyError == nil {
				result.SentCopyError = protocolError(ctx, "IMAP", err)
			}
		}
	}
	return result, nil
}

func (c *Client) imapSaveDraft(ctx context.Context, account Account, id string, input Submission) (Message, error) {
	if !strings.EqualFold(account.Address, input.Identity.Address) {
		return Message{}, ErrCredentials
	}
	conn, closeConn, err := c.imapAccount(ctx, account)
	if err != nil {
		return Message{}, err
	}
	defer closeConn()
	folder, err := c.specialFolder(conn, "drafts")
	if err != nil {
		return Message{}, protocolError(ctx, "IMAP", err)
	}
	var previous imapLocator
	if id != "" {
		previous, err = parseLocator(id)
		if err != nil || previous.Folder != folder {
			return Message{}, ErrNotFound
		}
		if !conn.Caps().Has(imap.CapUIDPlus) {
			return Message{}, ErrUnsupported
		}
		if err := selectLocator(conn, previous, false); err != nil {
			return Message{}, protocolError(ctx, "IMAP", err)
		}
		if _, _, err := imapFetch(conn, previous, false); err != nil {
			return Message{}, protocolError(ctx, "IMAP", err)
		}
	}
	raw, messageID, err := compose(input, true)
	if err != nil {
		return Message{}, err
	}
	locator, err := imapAppend(conn, folder, raw, messageID, imap.FlagDraft, imap.FlagSeen)
	if err != nil {
		return Message{}, protocolError(ctx, "IMAP", err)
	}
	if id != "" && previous != locator {
		if err := deleteIMAPCopy(conn, previous); err != nil {
			_ = deleteIMAPCopy(conn, locator)
			return Message{}, protocolError(ctx, "IMAP", err)
		}
	}
	if err := selectLocator(conn, locator, true); err != nil {
		return Message{}, protocolError(ctx, "IMAP", err)
	}
	result, _, err := imapFetch(conn, locator, false)
	return result, protocolError(ctx, "IMAP", err)
}
