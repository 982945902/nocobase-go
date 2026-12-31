package mailtransport

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	messagemail "github.com/emersion/go-message/mail"
)

const gmailUser = "/users/me"
const gmailArchive = "__archive__"

type gmailPart struct {
	PartID   string `json:"partId"`
	MIMEType string `json:"mimeType"`
	Filename string `json:"filename"`
	Headers  []struct{ Name, Value string }
	Parts    []gmailPart
	Body     struct {
		AttachmentID string `json:"attachmentId"`
		Data         string
		Size         int64
	}
}

type gmailMessage struct {
	ID           string
	ThreadID     string
	HistoryID    string
	LabelIDs     []string
	Snippet      string
	InternalDate string
	SizeEstimate int64
	Payload      gmailPart
	Raw          string
}

type gmailLabel struct {
	ID, Name, Type string
	MessagesUnread *int
}

func gmailFolder(label gmailLabel) Folder {
	folderType := "custom"
	switch label.ID {
	case "INBOX":
		folderType = "inbox"
	case "SENT":
		folderType = "sent"
	case "DRAFT":
		folderType = "drafts"
	case "TRASH":
		folderType = "trash"
	case "SPAM":
		folderType = "junk"
	}
	if label.Name == "" {
		label.Name = label.ID
	}
	return Folder{ProviderFolderID: label.ID, Name: label.Name, Type: folderType, Kind: "label", UnreadCount: label.MessagesUnread}
}

func (c *Client) gmailFolders(ctx context.Context, token string) ([]Folder, error) {
	var response struct{ Labels []gmailLabel }
	if err := c.apiJSON(ctx, token, http.MethodGet, gmailUser+"/labels", nil, &response); err != nil {
		return nil, err
	}
	folders := make([]Folder, 0, len(response.Labels))
	for _, label := range response.Labels {
		if label.ID != "" {
			folders = append(folders, gmailFolder(label))
		}
	}
	return append(folders, Folder{ProviderFolderID: gmailArchive, Name: "Archive", Type: "archive", Kind: "label"}), nil
}

func (c *Client) gmailProfile(ctx context.Context, credential Credential) (Authorization, error) {
	var profile struct{ EmailAddress string }
	if err := c.apiJSON(ctx, credential.AccessToken, http.MethodGet, gmailUser+"/profile", nil, &profile); err != nil {
		return Authorization{}, err
	}
	address := strings.ToLower(strings.TrimSpace(profile.EmailAddress))
	if address == "" {
		return Authorization{}, ErrCredentials
	}
	identity := OAuthIdentity{Address: address, IsPrimary: true, CanSend: true}
	authorized := Authorization{Address: address, Subject: address, Credential: credential, Identities: []OAuthIdentity{identity}}
	var aliases struct {
		SendAs []struct {
			SendAsEmail, DisplayName, Signature, VerificationStatus string
			IsPrimary                                               bool
		}
	}
	if err := c.apiJSON(ctx, credential.AccessToken, http.MethodGet, gmailUser+"/settings/sendAs", nil, &aliases); err == nil {
		for _, alias := range aliases.SendAs {
			if alias.SendAsEmail == "" {
				continue
			}
			identity := OAuthIdentity{Address: strings.ToLower(alias.SendAsEmail), DisplayName: alias.DisplayName, SignatureHTML: alias.Signature, IsPrimary: alias.IsPrimary, CanSend: alias.IsPrimary || alias.VerificationStatus == "accepted"}
			if identity.Address == address {
				identity.IsPrimary = true
				identity.CanSend = true
				authorized.Identities[0] = identity
				authorized.DisplayName = identity.DisplayName
			} else {
				authorized.Identities = append(authorized.Identities, identity)
			}
		}
	}
	return authorized, nil
}

func gmailPath(id string) string { return gmailUser + "/messages/" + url.PathEscape(id) }

func gmailDecode(encoded string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(encoded, "="))
}

func (part gmailPart) header(key string) string {
	for _, header := range part.Headers {
		if strings.EqualFold(header.Name, key) {
			return header.Value
		}
	}
	return ""
}

func normalizeGmail(raw gmailMessage) Message {
	out := emptyMessage()
	out.ProviderMessageID, out.ProviderConversationID, out.Preview, out.Size = raw.ID, raw.ThreadID, raw.Snippet, raw.SizeEstimate
	out.ProviderFolderIDs = append(out.ProviderFolderIDs, raw.LabelIDs...)
	if !slices.ContainsFunc(raw.LabelIDs, func(label string) bool {
		return slices.Contains([]string{"INBOX", "TRASH", "SPAM", "SENT", "DRAFT"}, label)
	}) {
		out.ProviderFolderIDs = append(out.ProviderFolderIDs, gmailArchive)
	}
	out.Read = !slices.Contains(raw.LabelIDs, "UNREAD")
	out.Starred = slices.Contains(raw.LabelIDs, "STARRED")
	out.Draft = slices.Contains(raw.LabelIDs, "DRAFT")
	if out.Draft {
		out.ProviderDraftMessageID = raw.ID
	}
	if stamp, err := strconv.ParseInt(raw.InternalDate, 10, 64); err == nil {
		out.ReceivedAt = iso(time.UnixMilli(stamp))
	}
	headers := make(map[string][]string, len(raw.Payload.Headers))
	for _, header := range raw.Payload.Headers {
		key := http.CanonicalHeaderKey(header.Name)
		headers[key] = append(headers[key], header.Value)
	}
	header := messagemail.HeaderFromMap(headers)
	out.Subject, _ = header.Subject()
	out.InternetMessageID, out.InReplyTo = header.Get("Message-ID"), header.Get("In-Reply-To")
	if references := strings.Fields(header.Get("References")); references != nil {
		out.References = references
	}
	if stamp, err := mail.ParseDate(header.Get("Date")); err == nil {
		out.SentAt = iso(stamp)
	}
	if from := mimeAddresses(header, "From"); len(from) > 0 {
		out.From = &from[0]
	}
	out.To, out.CC, out.BCC, out.ReplyTo = mimeAddresses(header, "To"), mimeAddresses(header, "Cc"), mimeAddresses(header, "Bcc"), mimeAddresses(header, "Reply-To")
	var collect func(gmailPart)
	collect = func(part gmailPart) {
		contentID := strings.Trim(part.header("Content-ID"), " <>")
		disposition := strings.ToLower(part.header("Content-Disposition"))
		if part.Filename != "" || contentID != "" || strings.HasPrefix(disposition, "attachment") || part.Body.AttachmentID != "" {
			id := part.Body.AttachmentID
			if id == "" {
				id = "part:" + part.PartID
			}
			name := part.Filename
			if name == "" {
				name = "attachment"
			}
			out.Attachments = append(out.Attachments, Attachment{ProviderAttachmentID: id, FileName: name, ContentType: part.MIMEType, ContentID: contentID, Inline: contentID != "" || strings.HasPrefix(disposition, "inline"), Size: part.Body.Size})
		} else if data, err := gmailDecode(part.Body.Data); err == nil {
			switch part.MIMEType {
			case "text/plain":
				out.Text = string(data)
			case "text/html":
				out.HTML = string(data)
			}
		}
		for _, child := range part.Parts {
			collect(child)
		}
	}
	collect(raw.Payload)
	return out
}

func (c *Client) gmailMessage(ctx context.Context, token, id string) (Message, error) {
	var raw gmailMessage
	if id == "" {
		return Message{}, ErrNotFound
	}
	if err := c.apiJSON(ctx, token, http.MethodGet, gmailPath(id)+"?format=full", nil, &raw); err != nil {
		return Message{}, err
	}
	if raw.ID == "" {
		return Message{}, ErrNotFound
	}
	return normalizeGmail(raw), nil
}

func (c *Client) gmailOriginal(ctx context.Context, token, id string) ([]byte, error) {
	var raw gmailMessage
	if err := c.apiJSON(ctx, token, http.MethodGet, gmailPath(id)+"?format=raw", nil, &raw); err != nil {
		return nil, err
	}
	if raw.Raw == "" {
		return nil, ErrNotFound
	}
	return decodeProviderBody(raw.Raw, true)
}

func decodeProviderBody(value string, urlEncoding bool) ([]byte, error) {
	if len(value) > base64.StdEncoding.EncodedLen(MaxOriginalBytes) {
		return nil, ErrTooLarge
	}
	var data []byte
	var err error
	if urlEncoding {
		data, err = gmailDecode(value)
	} else {
		data, err = base64.StdEncoding.DecodeString(value)
	}
	if err != nil {
		return nil, errors.New("mail provider returned invalid base64 content")
	}
	if len(data) > MaxOriginalBytes {
		return nil, ErrTooLarge
	}
	return data, nil
}

func (c *Client) gmailAttachment(ctx context.Context, token, id, attachmentID string) (Attachment, error) {
	var raw gmailMessage
	if err := c.apiJSON(ctx, token, http.MethodGet, gmailPath(id)+"?format=full", nil, &raw); err != nil {
		return Attachment{}, err
	}
	normalized := normalizeGmail(raw)
	for _, attachment := range normalized.Attachments {
		if attachment.ProviderAttachmentID != attachmentID {
			continue
		}
		var encoded string
		if partID, ok := strings.CutPrefix(attachmentID, "part:"); ok {
			var find func(gmailPart) string
			find = func(part gmailPart) string {
				if part.PartID == partID {
					return part.Body.Data
				}
				for _, child := range part.Parts {
					if value := find(child); value != "" {
						return value
					}
				}
				return ""
			}
			encoded = find(raw.Payload)
		} else {
			var response struct{ Data string }
			if err := c.apiJSON(ctx, token, http.MethodGet, gmailPath(id)+"/attachments/"+url.PathEscape(attachmentID), nil, &response); err != nil {
				return Attachment{}, err
			}
			encoded = response.Data
		}
		data, err := decodeProviderBody(encoded, true)
		if err != nil {
			return Attachment{}, err
		}
		attachment.Content, attachment.Size = data, int64(len(data))
		return attachment, nil
	}
	return Attachment{}, ErrNotFound
}

type gmailCursor struct {
	Baseline string
	Token    string
	Changes  bool
	Complete bool
	Scope    int
}

func (c *Client) gmailList(ctx context.Context, token string, options ListOptions, changes bool) (Page, error) {
	page := Page{Messages: []Message{}, DeletedProviderMessageIDs: []string{}}
	var cursor gmailCursor
	if options.Cursor != "" && !decodeOpaque(options.Cursor, "gmail-v1:", &cursor) {
		return page, ErrInvalidCursor
	}
	if cursor.Complete && changes {
		cursor = gmailCursor{Baseline: cursor.Baseline, Changes: true}
	}
	if cursor.Changes != changes || cursor.Baseline == "" && changes || cursor.Scope < 0 || cursor.Scope >= max(1, len(options.FolderIDs)) || cursor.Complete {
		return page, ErrInvalidCursor
	}
	if cursor.Baseline == "" {
		var profile struct{ HistoryID string }
		if err := c.apiJSON(ctx, token, http.MethodGet, gmailUser+"/profile", nil, &profile); err != nil {
			return page, err
		}
		if profile.HistoryID == "" {
			return page, ErrInvalidCursor
		}
		cursor.Baseline = profile.HistoryID
	}
	query := url.Values{"maxResults": {strconv.Itoa(pageLimit(options.Limit))}}
	if cursor.Token != "" {
		query.Set("pageToken", cursor.Token)
	}
	if !changes {
		if options.ReceivedAfter != "" {
			date, err := time.Parse(time.RFC3339, options.ReceivedAfter)
			if err != nil {
				return page, ErrInvalidCursor
			}
			query.Set("q", fmt.Sprintf("after:%d", date.Unix()))
		}
		query.Set("includeSpamTrash", "true")
		if len(options.FolderIDs) > 0 {
			label := options.FolderIDs[cursor.Scope]
			if label == gmailArchive {
				query.Set("q", strings.TrimSpace(query.Get("q")+" -in:inbox -in:trash -in:spam -in:sent -in:drafts"))
			} else {
				query.Set("labelIds", label)
			}
		}
		var response struct {
			Messages      []gmailMessage
			NextPageToken string
		}
		if err := c.apiJSON(ctx, token, http.MethodGet, gmailUser+"/messages?"+query.Encode(), nil, &response); err != nil {
			return page, err
		}
		for _, item := range response.Messages {
			message, err := c.gmailMessage(ctx, token, item.ID)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return page, err
			}
			page.Messages = append(page.Messages, message)
		}
		cursor.Token = response.NextPageToken
		if cursor.Token == "" && cursor.Scope+1 < len(options.FolderIDs) {
			cursor.Scope++
			page.NextCursor = encodeOpaque("gmail-v1:", cursor)
			return page, nil
		}
	} else {
		query.Set("startHistoryId", cursor.Baseline)
		type change struct {
			Message  gmailMessage
			LabelIDs []string
		}
		var response struct {
			History                  []struct{ MessagesAdded, MessagesDeleted, LabelsAdded, LabelsRemoved []change }
			NextPageToken, HistoryID string
		}
		if err := c.apiJSON(ctx, token, http.MethodGet, gmailUser+"/history?"+query.Encode(), nil, &response); err != nil {
			if errors.Is(err, ErrNotFound) {
				return page, ErrInvalidCursor
			}
			return page, err
		}
		touched, deleted := make(map[string]bool), make(map[string]bool)
		for _, history := range response.History {
			for _, list := range [][]change{history.MessagesAdded, history.LabelsAdded, history.LabelsRemoved} {
				for _, item := range list {
					touched[item.Message.ID] = true
				}
			}
			for _, item := range history.MessagesDeleted {
				deleted[item.Message.ID] = true
			}
			for _, item := range history.LabelsRemoved {
				for _, label := range item.LabelIDs {
					page.RemovedFromFolders = append(page.RemovedFromFolders, FolderRemoval{ProviderMessageID: item.Message.ID, ProviderFolderID: label})
				}
			}
		}
		for id := range touched {
			if id == "" || deleted[id] {
				continue
			}
			message, err := c.gmailMessage(ctx, token, id)
			if errors.Is(err, ErrNotFound) {
				deleted[id] = true
				continue
			}
			if err != nil {
				return page, err
			}
			if len(options.FolderIDs) == 0 || slices.ContainsFunc(message.ProviderFolderIDs, func(label string) bool { return slices.Contains(options.FolderIDs, label) }) {
				page.Messages = append(page.Messages, message)
			}
		}
		for id := range deleted {
			if id != "" {
				page.DeletedProviderMessageIDs = append(page.DeletedProviderMessageIDs, id)
			}
		}
		cursor.Token = response.NextPageToken
		if cursor.Token == "" && response.HistoryID != "" {
			cursor.Baseline = response.HistoryID
		}
	}
	if cursor.Token != "" {
		page.NextCursor = encodeOpaque("gmail-v1:", cursor)
	} else {
		page.SyncCursor = encodeOpaque("gmail-v1:", gmailCursor{Baseline: cursor.Baseline, Complete: true})
	}
	return page, nil
}

func (c *Client) gmailModify(ctx context.Context, token, id string, add, remove []string) error {
	return c.apiJSON(ctx, token, http.MethodPost, gmailPath(id)+"/modify", map[string][]string{"addLabelIds": add, "removeLabelIds": remove}, nil)
}

type gmailDraftResult struct {
	ID      string
	Message gmailMessage
}

func (c *Client) gmailWriteDraft(ctx context.Context, token, id string, payload map[string]string) (gmailDraftResult, error) {
	method, path := http.MethodPost, gmailUser+"/drafts"
	if id != "" {
		method, path = http.MethodPut, path+"/"+url.PathEscape(id)
	}
	var draft gmailDraftResult
	if err := c.apiJSON(ctx, token, method, path, map[string]any{"message": payload}, &draft); err != nil {
		return gmailDraftResult{}, err
	}
	if draft.ID == "" || draft.Message.ID == "" {
		return gmailDraftResult{}, ErrNotFound
	}
	return draft, nil
}

func (c *Client) gmailDraft(ctx context.Context, token, id string, input Submission) (Message, error) {
	if input.DraftProviderDraftID == "" && id != "" {
		if input.DraftProviderMessageID == "" {
			input.DraftProviderMessageID = id
		}
		resolved, err := c.gmailResolveDraft(ctx, token, input.DraftProviderMessageID)
		if err != nil {
			return Message{}, err
		}
		id = resolved
	}
	if err := c.addSourceAttachments(ctx, token, &input); err != nil {
		return Message{}, err
	}
	raw, _, err := compose(input, true)
	if err != nil {
		return Message{}, err
	}
	draft, err := c.gmailWriteDraft(ctx, token, id, gmailSubmission(raw, input.ProviderConversationID))
	if err != nil {
		return Message{}, err
	}
	message, err := c.gmailMessage(ctx, token, draft.Message.ID)
	if err != nil {
		return Message{}, err
	}
	message.ProviderDraftID, message.ProviderDraftMessageID, message.Draft = draft.ID, draft.Message.ID, true
	return message, nil
}

func gmailSubmission(raw []byte, thread string) map[string]string {
	message := map[string]string{"raw": base64.RawURLEncoding.EncodeToString(raw)}
	if thread != "" {
		message["threadId"] = thread
	}
	return message
}

func (c *Client) gmailSend(ctx context.Context, token string, input Submission) (SendResult, error) {
	if err := c.addSourceAttachments(ctx, token, &input); err != nil {
		return SendResult{Status: "failed"}, err
	}
	raw, messageID, err := compose(input, true)
	if err != nil {
		return SendResult{Status: "failed"}, err
	}
	path := gmailUser + "/messages/send"
	mimePayload := gmailSubmission(raw, input.ProviderConversationID)
	var payload any = mimePayload
	draftID := input.DraftProviderDraftID
	if draftID == "" && input.DraftProviderMessageID != "" {
		draftID, err = c.gmailResolveDraft(ctx, token, input.DraftProviderMessageID)
		if err != nil {
			return SendResult{Status: "failed"}, err
		}
	}
	if draftID != "" {
		draft, err := c.gmailWriteDraft(ctx, token, draftID, mimePayload)
		if err != nil {
			return SendResult{Status: "failed"}, err
		}
		path = gmailUser + "/drafts/send"
		payload = map[string]string{"id": draft.ID}
	}
	var response gmailMessage
	if err := c.apiJSON(ctx, token, http.MethodPost, path, payload, &response); err != nil {
		return apiSubmissionError(err)
	}
	return SendResult{Status: "accepted", ProviderMessageID: response.ID, InternetMessageID: messageID}, nil
}
