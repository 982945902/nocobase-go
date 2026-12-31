package mailtransport

import (
	"context"
	"errors"
	"strings"
)

func NewProviderClient(provider Provider, resolve CredentialResolver) *Client {
	return &Client{provider: &provider, resolve: resolve}
}

func (c *Client) providerAccount(ctx context.Context, account Account) error {
	if c.provider == nil || c.provider.Invoke == nil {
		return ErrUnsupported
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(account.Address) == "" || c.provider.Type == "" {
		return ErrCredentials
	}
	credential, err := c.credential(ctx, account)
	if err != nil {
		return err
	}
	if credential.Provider != c.provider.Type {
		return ErrCredentials
	}
	return nil
}

func (c *Client) invokeProvider(ctx context.Context, method string, account Account, input, output any) error {
	if err := c.providerAccount(ctx, account); err != nil {
		return err
	}
	return c.provider.Invoke(ctx, method, account, input, output)
}

func (c *Client) providerListFolders(ctx context.Context, account Account) ([]Folder, error) {
	if err := c.providerAccount(ctx, account); err != nil {
		return nil, err
	}
	var folders []Folder
	input := struct {
		Limit  int    `json:"limit"`
		Cursor string `json:"cursor,omitempty"`
	}{Limit: pageLimit(0)}
	var visited map[string]struct{}
	for {
		var out struct {
			Folders    []Folder `json:"folders"`
			NextCursor string   `json:"nextCursor"`
		}
		if err := c.provider.Invoke(ctx, "listFolders", account, input, &out); err != nil {
			return nil, err
		}
		folders = append(folders, out.Folders...)
		if out.NextCursor == "" {
			return folders, nil
		}
		if _, repeated := visited[out.NextCursor]; repeated {
			return nil, ErrInvalidCursor
		}
		if visited == nil {
			visited = make(map[string]struct{})
		}
		visited[out.NextCursor] = struct{}{}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		input.Cursor = out.NextCursor
	}
}

type providerSyncCursor struct {
	Value string `json:"value"`
}

func optionalProviderCursor(value string) *providerSyncCursor {
	if value == "" {
		return nil
	}
	return &providerSyncCursor{Value: value}
}

func (c *Client) GetCurrentSyncCursor(ctx context.Context, account Account) (string, error) {
	var out providerSyncCursor
	if err := c.invokeProvider(ctx, "getCurrentSyncCursor", account, nil, &out); err != nil {
		return "", err
	}
	return out.Value, nil
}

func (c *Client) providerListMessages(ctx context.Context, account Account, options ListOptions) (Page, error) {
	input := struct {
		FolderIDs      []string            `json:"providerFolderIds,omitempty"`
		ReceivedAfter  string              `json:"receivedAfter,omitempty"`
		Cursor         string              `json:"cursor,omitempty"`
		BaselineCursor *providerSyncCursor `json:"baselineCursor,omitempty"`
		Limit          int                 `json:"limit"`
	}{
		FolderIDs: options.FolderIDs, ReceivedAfter: options.ReceivedAfter,
		Cursor: options.Cursor, BaselineCursor: optionalProviderCursor(options.BaselineCursor), Limit: pageLimit(options.Limit),
	}
	var out struct {
		Messages   []Message          `json:"messages"`
		NextCursor string             `json:"nextCursor"`
		SyncCursor providerSyncCursor `json:"syncCursor"`
	}
	if err := c.invokeProvider(ctx, "listMessages", account, input, &out); err != nil {
		return Page{}, err
	}
	return Page{Messages: out.Messages, NextCursor: out.NextCursor, SyncCursor: out.SyncCursor.Value}, nil
}

func (c *Client) providerListChanges(ctx context.Context, account Account, options ListOptions) (Page, error) {
	input := struct {
		Cursor                  *providerSyncCursor `json:"cursor,omitempty"`
		KnownProviderMessageIDs []string            `json:"knownProviderMessageIds,omitempty"`
		Limit                   int                 `json:"limit"`
	}{Cursor: optionalProviderCursor(options.Cursor), KnownProviderMessageIDs: options.KnownProviderMessageIDs, Limit: pageLimit(options.Limit)}
	var out struct {
		Messages                  []Message          `json:"messages"`
		RemovedFromFolders        []FolderRemoval    `json:"removedFromFolders"`
		DeletedProviderMessageIDs []string           `json:"deletedProviderMessageIds"`
		NextCursor                providerSyncCursor `json:"nextCursor"`
		HasMore                   bool               `json:"hasMore"`
	}
	if err := c.invokeProvider(ctx, "listChanges", account, input, &out); err != nil {
		return Page{}, err
	}
	page := Page{
		Messages:                  out.Messages,
		RemovedFromFolders:        out.RemovedFromFolders,
		DeletedProviderMessageIDs: out.DeletedProviderMessageIDs,
		SyncCursor:                out.NextCursor.Value,
	}
	if out.HasMore {
		if out.NextCursor.Value == "" || out.NextCursor.Value == options.Cursor {
			return Page{}, ErrInvalidCursor
		}
		page.NextCursor = out.NextCursor.Value
	}
	return page, nil
}

type providerAttachmentContent struct {
	Attachment
	Content []byte `json:"content"`
}

func (c *Client) providerAttachment(ctx context.Context, account Account, id, attachmentID string) (Attachment, error) {
	if id == "" || attachmentID == "" {
		return Attachment{}, ErrNotFound
	}
	input := map[string]string{"providerMessageId": id, "providerAttachmentId": attachmentID}
	var out providerAttachmentContent
	if err := c.invokeProvider(ctx, "getAttachment", account, input, &out); err != nil {
		return Attachment{}, err
	}
	if out.Size > MaxOriginalBytes || len(out.Content) > MaxOriginalBytes {
		return Attachment{}, ErrTooLarge
	}
	if out.Size != int64(len(out.Content)) {
		return Attachment{}, errors.New("mail attachment size does not match provider content")
	}
	out.Attachment.ProviderAttachmentID = attachmentID
	out.Attachment.Content = out.Content
	return out.Attachment, nil
}

func (c *Client) providerSetFlag(ctx context.Context, account Account, method, id string, value bool) error {
	if id == "" {
		return ErrNotFound
	}
	return c.invokeProvider(ctx, method, account, map[string]any{"providerMessageId": id, "value": value}, nil)
}

func (c *Client) providerSend(ctx context.Context, account Account, submission Submission) (SendResult, error) {
	failed := SendResult{Status: "failed"}
	if err := c.providerAccount(ctx, account); err != nil {
		return failed, err
	}
	if !strings.EqualFold(account.Address, submission.Identity.Address) {
		return failed, ErrCredentials
	}
	attachments, err := providerSendAttachments(submission.Attachments)
	if err != nil {
		return failed, err
	}
	input := map[string]any{
		"trackingId": submission.TrackingID,
		"identity": map[string]any{
			"accountId": account.ID, "address": submission.Identity.Address,
			"displayName": submission.Identity.Name, "isPrimary": true, "canSend": true,
		},
		"message": struct {
			To                            []Address                   `json:"to"`
			CC                            []Address                   `json:"cc"`
			BCC                           []Address                   `json:"bcc"`
			Subject                       string                      `json:"subject"`
			Text                          string                      `json:"text"`
			HTML                          string                      `json:"html,omitempty"`
			Attachments                   []providerAttachmentContent `json:"attachments"`
			InternetMessageID             string                      `json:"internetMessageId,omitempty"`
			InReplyTo                     string                      `json:"inReplyTo,omitempty"`
			References                    []string                    `json:"references"`
			ProviderConversationID        string                      `json:"providerConversationId,omitempty"`
			DraftProviderMessageID        string                      `json:"draftProviderMessageId,omitempty"`
			DraftProviderDraftID          string                      `json:"draftProviderDraftId,omitempty"`
			ReplyToProviderMessageID      string                      `json:"replyToProviderMessageId,omitempty"`
			ForwardOfProviderMessageID    string                      `json:"forwardOfProviderMessageId,omitempty"`
			RetainedProviderAttachmentIDs []string                    `json:"retainedProviderAttachmentIds,omitempty"`
			ForwardBodyIncluded           bool                        `json:"forwardBodyIncluded,omitempty"`
			ReplyBodyIncluded             bool                        `json:"replyBodyIncluded,omitempty"`
		}{
			To: nonnilSlice(submission.To), CC: nonnilSlice(submission.CC), BCC: nonnilSlice(submission.BCC),
			Subject: submission.Subject, Text: submission.Text, HTML: submission.HTML, Attachments: attachments,
			InternetMessageID: submission.InternetMessageID, InReplyTo: submission.InReplyTo, References: nonnilSlice(submission.References),
			ProviderConversationID: submission.ProviderConversationID, DraftProviderMessageID: submission.DraftProviderMessageID,
			DraftProviderDraftID: submission.DraftProviderDraftID, ReplyToProviderMessageID: submission.ReplyToProviderMessageID,
			ForwardOfProviderMessageID: submission.ForwardOfProviderMessageID, RetainedProviderAttachmentIDs: submission.RetainedProviderAttachmentIDs,
			ForwardBodyIncluded: submission.ForwardBodyIncluded, ReplyBodyIncluded: submission.ReplyBodyIncluded,
		},
	}
	var out struct {
		Status            string         `json:"status"`
		ProviderMessageID string         `json:"providerMessageId"`
		InternetMessageID string         `json:"internetMessageId"`
		SentCopyError     *ProviderError `json:"sentCopyError"`
		RecipientError    *ProviderError `json:"recipientError"`
		Error             *ProviderError `json:"error"`
	}
	if err := ctx.Err(); err != nil {
		return failed, err
	}
	if err := c.provider.Invoke(ctx, "sendMessage", account, input, &out); err != nil {
		return failed, err
	}
	switch out.Status {
	case "accepted":
		result := SendResult{Status: out.Status, ProviderMessageID: out.ProviderMessageID, InternetMessageID: out.InternetMessageID}
		if out.SentCopyError != nil {
			result.SentCopyError = out.SentCopyError
		}
		if out.RecipientError != nil {
			result.RecipientError = out.RecipientError
		}
		return result, nil
	case "failed", "submission_unknown":
		if out.Error != nil {
			return SendResult{Status: out.Status}, out.Error
		}
	}
	return SendResult{Status: "submission_unknown"}, errors.New("invalid mail provider submission result")
}

func providerSendAttachments(items []Attachment) ([]providerAttachmentContent, error) {
	result := make([]providerAttachmentContent, 0, len(items))
	var remaining int64 = MaxOriginalBytes
	for _, item := range items {
		if item.Size > remaining {
			return nil, ErrTooLarge
		}
		remaining -= item.Size
		data := item.Content
		if item.Open != nil {
			stream, err := openAttachment(item)
			if err != nil {
				return nil, err
			}
			data, err = readLimited(stream, item.Size)
			_ = stream.Close()
			if err != nil {
				return nil, err
			}
		}
		if int64(len(data)) != item.Size {
			return nil, errors.New("mail attachment size changed before submission")
		}
		result = append(result, providerAttachmentContent{Attachment: item, Content: nonnilSlice(data)})
	}
	return result, nil
}

func nonnilSlice[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}
