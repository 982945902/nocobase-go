package mailtransport

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

func (c *Client) authorizationProfile(ctx context.Context, credential Credential) (Authorization, error) {
	if c.config.Provider == "gmail" {
		return c.gmailProfile(ctx, credential)
	}
	return c.graphProfile(ctx, credential)
}

func (c *Client) apiFolders(ctx context.Context, account Account) ([]Folder, error) {
	token, err := c.access(ctx, account)
	if err != nil {
		return nil, err
	}
	if c.config.Provider == "gmail" {
		return c.gmailFolders(ctx, token)
	}
	return c.graphFolders(ctx, token)
}

func (c *Client) apiList(ctx context.Context, account Account, options ListOptions, changes bool) (Page, error) {
	token, err := c.access(ctx, account)
	if err != nil {
		return Page{}, err
	}
	if c.config.Provider == "gmail" {
		return c.gmailList(ctx, token, options, changes)
	}
	return c.graphList(ctx, token, options, changes)
}

func (c *Client) apiMessage(ctx context.Context, account Account, id string) (Message, error) {
	token, err := c.access(ctx, account)
	if err != nil {
		return Message{}, err
	}
	if c.config.Provider == "gmail" {
		return c.gmailMessage(ctx, token, id)
	}
	return c.graphMessage(ctx, token, id)
}

func (c *Client) apiOriginal(ctx context.Context, account Account, id string) ([]byte, error) {
	if id == "" {
		return nil, ErrNotFound
	}
	token, err := c.access(ctx, account)
	if err != nil {
		return nil, err
	}
	if c.config.Provider == "gmail" {
		return c.gmailOriginal(ctx, token, id)
	}
	return c.apiBytes(ctx, token, http.MethodGet, graphPath(id)+"/$value", MaxOriginalBytes)
}

func (c *Client) apiAttachment(ctx context.Context, account Account, id, attachmentID string) (Attachment, error) {
	if id == "" || attachmentID == "" {
		return Attachment{}, ErrNotFound
	}
	token, err := c.access(ctx, account)
	if err != nil {
		return Attachment{}, err
	}
	if c.config.Provider == "gmail" {
		return c.gmailAttachment(ctx, token, id, attachmentID)
	}
	return c.graphAttachment(ctx, token, id, attachmentID)
}

func (c *Client) apiFlag(ctx context.Context, account Account, id, name string, value bool) error {
	if id == "" {
		return ErrNotFound
	}
	token, err := c.access(ctx, account)
	if err != nil {
		return err
	}
	if c.config.Provider == "gmail" {
		label, add := "STARRED", value
		if name == "read" {
			label, add = "UNREAD", !value
		}
		if add {
			return c.gmailModify(ctx, token, id, []string{label}, []string{})
		}
		return c.gmailModify(ctx, token, id, []string{}, []string{label})
	}
	var data any = map[string]bool{"isRead": value}
	if name == "starred" {
		status := "notFlagged"
		if value {
			status = "flagged"
		}
		data = map[string]any{"flag": map[string]string{"flagStatus": status}}
	}
	return c.apiJSON(ctx, token, http.MethodPatch, graphPath(id), data, nil)
}

func (c *Client) apiMove(ctx context.Context, account Account, id, destination string) (string, error) {
	if id == "" {
		return "", ErrNotFound
	}
	token, err := c.access(ctx, account)
	if err != nil {
		return "", err
	}
	if c.config.Provider == "microsoft" {
		return c.graphMove(ctx, token, id, destination)
	}
	switch destination {
	case "TRASH":
		err = c.apiJSON(ctx, token, http.MethodPost, gmailPath(id)+"/trash", nil, nil)
	case "INBOX":
		err = c.gmailModify(ctx, token, id, []string{"INBOX"}, []string{"SPAM", "TRASH"})
	case "SPAM":
		err = c.gmailModify(ctx, token, id, []string{"SPAM"}, []string{"INBOX", "TRASH"})
	case gmailArchive, "ARCHIVE", "archive":
		err = c.gmailModify(ctx, token, id, []string{}, []string{"INBOX", "TRASH", "SPAM"})
	default:
		err = c.gmailModify(ctx, token, id, []string{destination}, []string{"INBOX", "TRASH", "SPAM"})
	}
	if err != nil {
		return "", err
	}
	return id, nil
}

func (c *Client) apiDelete(ctx context.Context, account Account, id string, permanently bool) error {
	if id == "" {
		return ErrNotFound
	}
	token, err := c.access(ctx, account)
	if err != nil {
		return err
	}
	if c.config.Provider == "gmail" {
		if !permanently {
			return c.apiJSON(ctx, token, http.MethodPost, gmailPath(id)+"/trash", nil, nil)
		}
		return c.apiJSON(ctx, token, http.MethodDelete, gmailPath(id), nil, nil)
	}
	if !permanently {
		_, err = c.graphMove(ctx, token, id, "deleteditems")
		return err
	}
	return c.apiJSON(ctx, token, http.MethodDelete, graphPath(id), nil, nil)
}

func (c *Client) CreateLabel(ctx context.Context, account Account, name string) (Folder, error) {
	if c.config.Provider != "gmail" {
		return Folder{}, ErrUnsupported
	}
	if strings.TrimSpace(name) == "" {
		return Folder{}, errors.New("mail label name is required")
	}
	token, err := c.access(ctx, account)
	if err != nil {
		return Folder{}, err
	}
	var result gmailLabel
	if err := c.apiJSON(ctx, token, http.MethodPost, gmailUser+"/labels", map[string]string{"name": name, "labelListVisibility": "labelShow", "messageListVisibility": "show"}, &result); err != nil {
		return Folder{}, err
	}
	return gmailFolder(result), nil
}

func (c *Client) UpdateLabels(ctx context.Context, account Account, id string, add, remove []string) error {
	if c.config.Provider != "gmail" {
		return ErrUnsupported
	}
	if id == "" {
		return ErrNotFound
	}
	token, err := c.access(ctx, account)
	if err != nil {
		return err
	}
	if add == nil {
		add = []string{}
	}
	if remove == nil {
		remove = []string{}
	}
	return c.gmailModify(ctx, token, id, add, remove)
}

func (c *Client) apiSaveDraft(ctx context.Context, account Account, id string, input Submission) (Message, error) {
	token, err := c.access(ctx, account)
	if err != nil {
		return Message{}, err
	}
	if c.config.Provider == "gmail" {
		if input.DraftProviderDraftID != "" {
			id = input.DraftProviderDraftID
		}
		return c.gmailDraft(ctx, token, id, input)
	}
	if input.DraftProviderMessageID != "" {
		id = input.DraftProviderMessageID
	}
	saved, _, err := c.graphComposeDraft(ctx, token, id, input)
	if err != nil {
		return Message{}, err
	}
	return c.graphMessage(ctx, token, saved)
}

func (c *Client) apiSend(ctx context.Context, account Account, input Submission) (SendResult, error) {
	token, err := c.access(ctx, account)
	if err != nil {
		return SendResult{Status: "failed"}, err
	}
	if c.config.Provider == "gmail" {
		return c.gmailSend(ctx, token, input)
	}
	id := input.DraftProviderMessageID
	if id == "" {
		id = input.DraftProviderDraftID
	}
	var attachmentSize int64
	for _, item := range input.Attachments {
		if item.Size < 0 || item.Size > MaxOriginalBytes-attachmentSize {
			return SendResult{Status: "failed"}, ErrTooLarge
		}
		attachmentSize += item.Size
	}
	if id != "" || input.ReplyToProviderMessageID != "" || input.ForwardOfProviderMessageID != "" || attachmentSize >= graphSimpleAttachmentLimit {
		id, messageID, err := c.graphComposeDraft(ctx, token, id, input)
		if err != nil {
			return SendResult{Status: "failed"}, err
		}
		if err := c.apiJSON(ctx, token, http.MethodPost, graphPath(id)+"/send", nil, nil); err != nil {
			return apiSubmissionError(err)
		}
		return SendResult{Status: "accepted", ProviderMessageID: id, InternetMessageID: messageID}, nil
	}
	message := graphDraftFields(input)
	attachments := make([]map[string]any, 0, len(input.Attachments))
	for _, attachment := range input.Attachments {
		data, err := graphAttachmentData(attachment)
		if err != nil {
			return SendResult{Status: "failed"}, err
		}
		attachments = append(attachments, graphAttachmentInput(attachment, data))
	}
	message["attachments"] = attachments
	if err := c.apiJSON(ctx, token, http.MethodPost, "/me/sendMail", map[string]any{"message": message, "saveToSentItems": true}, nil); err != nil {
		return apiSubmissionError(err)
	}
	return SendResult{Status: "accepted"}, nil
}

func decodeJSONResponse(resp *http.Response, target any) error {
	data, err := readLimited(resp.Body, maxProviderJSON)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, target); err != nil {
		return errors.New("invalid JSON from mail provider")
	}
	return nil
}

func htmlText(text string) string { return strings.ReplaceAll(html.EscapeString(text), "\n", "<br>") }

func (c *Client) addSourceAttachments(ctx context.Context, token string, input *Submission) error {
	if input.ForwardOfProviderMessageID != "" {
		source, err := c.gmailMessage(ctx, token, input.ForwardOfProviderMessageID)
		if err != nil {
			return err
		}
		if !input.ForwardBodyIncluded {
			input.Text += "\n\n---------- Forwarded message ---------\nSubject: " + source.Subject + "\n\n" + source.Text
			if source.HTML != "" {
				if input.HTML == "" {
					input.HTML = htmlText(input.Text)
				}
				input.HTML += "<br><br>" + source.HTML
			}
		}
		input.Attachments = slices.Clone(input.Attachments)
		for _, item := range source.Attachments {
			attachment, err := c.gmailAttachment(ctx, token, source.ProviderMessageID, item.ProviderAttachmentID)
			if err != nil {
				return err
			}
			input.Attachments = append(input.Attachments, attachment)
		}
	}
	if input.DraftProviderMessageID != "" && len(input.RetainedProviderAttachmentIDs) > 0 {
		input.Attachments = slices.Clone(input.Attachments)
		for _, id := range input.RetainedProviderAttachmentIDs {
			attachment, err := c.gmailAttachment(ctx, token, input.DraftProviderMessageID, id)
			if err != nil {
				return err
			}
			input.Attachments = append(input.Attachments, attachment)
		}
	}
	return nil
}

func (c *Client) gmailResolveDraft(ctx context.Context, token, id string) (string, error) {
	path := gmailUser + "/drafts?maxResults=100"
	seen := map[string]bool{}
	for path != "" {
		if seen[path] {
			return "", ErrInvalidCursor
		}
		seen[path] = true
		var page struct {
			Drafts []struct {
				ID      string
				Message gmailMessage
			}
			NextPageToken string
		}
		if err := c.apiJSON(ctx, token, http.MethodGet, path, nil, &page); err != nil {
			return "", err
		}
		for _, draft := range page.Drafts {
			if draft.Message.ID == id || draft.ID == id {
				return draft.ID, nil
			}
		}
		path = ""
		if page.NextPageToken != "" {
			path = gmailUser + "/drafts?maxResults=100&pageToken=" + url.QueryEscape(page.NextPageToken)
		}
	}
	return "", ErrNotFound
}
