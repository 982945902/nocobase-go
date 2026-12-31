package mailtransport

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

type graphAddress struct {
	EmailAddress Address `json:"emailAddress"`
}

type graphMessage struct {
	ID, InternetMessageID, ConversationID, ParentFolderID, Subject, BodyPreview, ReceivedDateTime, SentDateTime string
	IsRead, IsDraft, HasAttachments                                                                             bool
	From                                                                                                        graphAddress
	ToRecipients, CCRecipients, BCCRecipients, ReplyTo                                                          []graphAddress
	Body                                                                                                        struct{ ContentType, Content string }
	Flag                                                                                                        struct{ FlagStatus string }
	Removed                                                                                                     *struct{ Reason string } `json:"@removed"`
	InternetMessageHeaders                                                                                      []struct{ Name, Value string }
}

type graphPage[T any] struct {
	Value []T
	Next  string `json:"@odata.nextLink"`
	Delta string `json:"@odata.deltaLink"`
}

type graphFolder struct {
	ID, DisplayName, WellKnownName string
	ChildFolderCount               int
	UnreadItemCount                *int
}

type graphAttachment struct {
	ID, Name, ContentType, ContentID, ContentBytes string
	OutlookType                                    string `json:"@odata.type"`
	Size                                           int64
	IsInline                                       bool
}

func (a graphAttachment) normalized() Attachment {
	return Attachment{ProviderAttachmentID: a.ID, FileName: a.Name, ContentType: a.ContentType, ContentID: a.ContentID, Inline: a.IsInline, Size: a.Size}
}

func graphPath(id string) string       { return "/me/messages/" + url.PathEscape(id) }
func graphFolderPath(id string) string { return "/me/mailFolders/" + url.PathEscape(id) }

func (c *Client) graphProfile(ctx context.Context, credential Credential) (Authorization, error) {
	var profile struct {
		ID, DisplayName, Mail, UserPrincipalName string
		ProxyAddresses                           []string
	}
	if err := c.apiJSON(ctx, credential.AccessToken, http.MethodGet, "/me?$select=id,displayName,mail,userPrincipalName,proxyAddresses", nil, &profile); err != nil {
		return Authorization{}, err
	}
	address := strings.ToLower(strings.TrimSpace(profile.Mail))
	if address == "" {
		address = strings.ToLower(strings.TrimSpace(profile.UserPrincipalName))
	}
	if address == "" || profile.ID == "" {
		return Authorization{}, ErrCredentials
	}
	result := Authorization{Address: address, Subject: profile.ID, DisplayName: profile.DisplayName, Credential: credential, Identities: []OAuthIdentity{{Address: address, DisplayName: profile.DisplayName, IsPrimary: true, CanSend: true}}}
	seen := map[string]bool{address: true}
	for _, alias := range profile.ProxyAddresses {
		protocol, value, _ := strings.Cut(alias, ":")
		value = strings.ToLower(strings.TrimSpace(value))
		if !strings.EqualFold(protocol, "smtp") || value == "" || seen[value] {
			continue
		}
		seen[value] = true
		result.Identities = append(result.Identities, OAuthIdentity{Address: value, DisplayName: profile.DisplayName, CanSend: true})
	}
	return result, nil
}

func (c *Client) graphFolders(ctx context.Context, token string) ([]Folder, error) {
	var folders []Folder
	seen := make(map[string]bool)
	queue := []string{"/me/mailFolders?$top=100"}
	for len(queue) > 0 {
		path := queue[0]
		queue = queue[1:]
		if seen[path] {
			return nil, ErrInvalidCursor
		}
		seen[path] = true
		var result graphPage[graphFolder]
		if err := c.apiJSON(ctx, token, http.MethodGet, path, nil, &result); err != nil {
			return nil, err
		}
		if result.Next != "" {
			queue = append(queue, result.Next)
		}
		for _, raw := range result.Value {
			if raw.ID == "" {
				continue
			}
			name := raw.WellKnownName
			if name == "" {
				name = raw.DisplayName
			}
			kind := folderType(name, nil)
			switch strings.ToLower(name) {
			case "sentitems", "已发送", "已发送邮件":
				kind = "sent"
			case "deleteditems", "已删除", "已删除邮件":
				kind = "trash"
			case "junkemail", "垃圾邮件":
				kind = "junk"
			case "收件箱":
				kind = "inbox"
			case "草稿", "草稿箱":
				kind = "drafts"
			case "存档":
				kind = "archive"
			}
			folders = append(folders, Folder{ProviderFolderID: raw.ID, Name: raw.DisplayName, Type: kind, Kind: "folder", UnreadCount: raw.UnreadItemCount})
			if raw.ChildFolderCount > 0 {
				queue = append(queue, graphFolderPath(raw.ID)+"/childFolders?$top=100")
			}
		}
	}
	return folders, nil
}

func graphAddresses(raw []graphAddress) []Address {
	result := make([]Address, 0, len(raw))
	for _, item := range raw {
		if item.EmailAddress.Address != "" {
			result = append(result, item.EmailAddress)
		}
	}
	return result
}

func normalizeGraph(raw graphMessage) Message {
	out := emptyMessage()
	out.ProviderMessageID, out.ProviderConversationID, out.InternetMessageID = raw.ID, raw.ConversationID, raw.InternetMessageID
	if raw.ParentFolderID != "" {
		out.ProviderFolderIDs = append(out.ProviderFolderIDs, raw.ParentFolderID)
	}
	if raw.From.EmailAddress.Address != "" {
		out.From = &raw.From.EmailAddress
	}
	out.To, out.CC, out.BCC, out.ReplyTo = graphAddresses(raw.ToRecipients), graphAddresses(raw.CCRecipients), graphAddresses(raw.BCCRecipients), graphAddresses(raw.ReplyTo)
	out.Subject, out.Preview = raw.Subject, raw.BodyPreview
	if stamp, err := time.Parse(time.RFC3339, raw.ReceivedDateTime); err == nil {
		out.ReceivedAt = iso(stamp)
	}
	if stamp, err := time.Parse(time.RFC3339, raw.SentDateTime); err == nil {
		out.SentAt = iso(stamp)
	}
	out.Read, out.Starred, out.Draft = raw.IsRead, strings.EqualFold(raw.Flag.FlagStatus, "flagged"), raw.IsDraft
	if out.Draft {
		out.ProviderDraftID, out.ProviderDraftMessageID = raw.ID, raw.ID
	}
	if strings.EqualFold(raw.Body.ContentType, "html") {
		out.HTML = raw.Body.Content
	} else {
		out.Text = raw.Body.Content
	}
	for _, header := range raw.InternetMessageHeaders {
		switch strings.ToLower(header.Name) {
		case "in-reply-to":
			out.InReplyTo = header.Value
		case "references":
			if refs := strings.Fields(header.Value); refs != nil {
				out.References = refs
			}
		}
	}
	return out
}

const graphSelect = "id,internetMessageId,conversationId,parentFolderId,from,toRecipients,ccRecipients,bccRecipients,replyTo,subject,bodyPreview,body,receivedDateTime,sentDateTime,isRead,isDraft,flag,hasAttachments,internetMessageHeaders"

func (c *Client) graphMessage(ctx context.Context, token, id string) (Message, error) {
	if id == "" {
		return Message{}, ErrNotFound
	}
	var raw graphMessage
	if err := c.apiJSON(ctx, token, http.MethodGet, graphPath(id)+"?$select="+graphSelect, nil, &raw); err != nil {
		return Message{}, err
	}
	return c.graphNormalize(ctx, token, raw)
}

func (c *Client) graphNormalize(ctx context.Context, token string, raw graphMessage) (Message, error) {
	if raw.ID == "" {
		return Message{}, ErrNotFound
	}
	message := normalizeGraph(raw)
	if raw.HasAttachments || strings.Contains(strings.ToLower(message.HTML), "cid:") {
		attachments, err := c.graphAttachments(ctx, token, raw.ID)
		if err != nil {
			return Message{}, err
		}
		message.Attachments = attachments
	}
	return message, nil
}

func (c *Client) graphAttachments(ctx context.Context, token, id string) ([]Attachment, error) {
	path := graphPath(id) + "/attachments?$select=id,name,contentType,size,isInline,contentId"
	attachments := []Attachment{}
	seen := make(map[string]bool)
	for path != "" {
		if seen[path] {
			return nil, ErrInvalidCursor
		}
		seen[path] = true
		var response graphPage[graphAttachment]
		if err := c.apiJSON(ctx, token, http.MethodGet, path, nil, &response); err != nil {
			return nil, err
		}
		for _, attachment := range response.Value {
			if attachment.ID != "" {
				attachments = append(attachments, attachment.normalized())
			}
		}
		path = response.Next
	}
	return attachments, nil
}

func (c *Client) graphAttachment(ctx context.Context, token, id, attachmentID string) (Attachment, error) {
	path := graphPath(id) + "/attachments/" + url.PathEscape(attachmentID)
	var raw graphAttachment
	if err := c.apiJSON(ctx, token, http.MethodGet, path, nil, &raw); err != nil {
		return Attachment{}, err
	}
	result := raw.normalized()
	if result.ProviderAttachmentID == "" {
		return Attachment{}, ErrNotFound
	}
	var err error
	if raw.ContentBytes != "" {
		result.Content, err = decodeProviderBody(raw.ContentBytes, false)
	} else if raw.Size > 0 {
		result.Content, err = c.apiBytes(ctx, token, http.MethodGet, path+"/$value", MaxOriginalBytes)
	}
	if err != nil {
		return Attachment{}, err
	}
	result.Size = int64(len(result.Content))
	return result, nil
}

type graphCursor struct {
	Folders  []string
	Index    int
	Next     string
	Deltas   map[string]string
	Changes  bool
	Complete bool
}

func (c *Client) graphList(ctx context.Context, token string, options ListOptions, changes bool) (Page, error) {
	result := Page{Messages: []Message{}, DeletedProviderMessageIDs: []string{}}
	var cursor graphCursor
	if options.Cursor != "" && !decodeOpaque(options.Cursor, "graph-v1:", &cursor) {
		return result, ErrInvalidCursor
	}
	if cursor.Index < 0 || cursor.Index > len(cursor.Folders) || (cursor.Complete && !changes) {
		return result, ErrInvalidCursor
	}
	if options.Cursor == "" || cursor.Complete {
		scopes := slices.Clone(options.FolderIDs)
		if len(scopes) == 0 {
			folders, err := c.graphFolders(ctx, token)
			if err != nil {
				return result, err
			}
			for _, folder := range folders {
				scopes = append(scopes, folder.ProviderFolderID)
			}
		}
		slices.Sort(scopes)
		scopes = slices.Compact(scopes)
		deltas := cursor.Deltas
		if deltas == nil {
			deltas = make(map[string]string)
		}
		cursor = graphCursor{Folders: scopes, Deltas: deltas, Changes: changes}
	} else if cursor.Changes != changes || cursor.Deltas == nil {
		return result, ErrInvalidCursor
	}
	if cursor.Index == len(cursor.Folders) {
		cursor.Complete = true
		result.SyncCursor = encodeOpaque("graph-v1:", cursor)
		return result, nil
	}
	folder := cursor.Folders[cursor.Index]
	path := cursor.Next
	if path == "" {
		path = cursor.Deltas[folder]
	}
	if path == "" {
		query := url.Values{"$select": {graphSelect}, "$top": {strconv.Itoa(pageLimit(options.Limit))}}
		// Delta's filters have stricter supported operators. Filter the normalized timestamp as well.
		if options.ReceivedAfter != "" {
			if _, err := time.Parse(time.RFC3339, options.ReceivedAfter); err != nil {
				return result, ErrInvalidCursor
			}
			query.Set("$filter", "receivedDateTime ge "+options.ReceivedAfter)
		}
		path = graphFolderPath(folder) + "/messages/delta?" + query.Encode()
	}
	var page graphPage[graphMessage]
	if err := c.apiJSON(ctx, token, http.MethodGet, path, nil, &page); err != nil {
		var response *providerHTTPError
		if errors.As(err, &response) && response.code == 410 {
			return result, ErrInvalidCursor
		}
		return result, err
	}
	for _, item := range page.Value {
		if item.ID == "" {
			continue
		}
		if item.Removed != nil {
			message, err := c.graphMessage(ctx, token, item.ID)
			if errors.Is(err, ErrNotFound) {
				result.DeletedProviderMessageIDs = append(result.DeletedProviderMessageIDs, item.ID)
			} else if err != nil {
				return result, err
			} else {
				result.Messages = append(result.Messages, message)
				if !slices.Contains(message.ProviderFolderIDs, folder) {
					result.RemovedFromFolders = append(result.RemovedFromFolders, FolderRemoval{ProviderMessageID: item.ID, ProviderFolderID: folder})
				}
			}
			continue
		}
		message, err := c.graphNormalize(ctx, token, item)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return result, err
		}
		if len(message.ProviderFolderIDs) == 0 {
			message.ProviderFolderIDs = append(message.ProviderFolderIDs, folder)
		}
		result.Messages = append(result.Messages, message)
	}
	if page.Next != "" {
		cursor.Next = page.Next
	} else {
		if page.Delta == "" {
			return result, ErrInvalidCursor
		}
		cursor.Deltas[folder] = page.Delta
		cursor.Next = ""
		cursor.Index++
	}
	if cursor.Index < len(cursor.Folders) {
		result.NextCursor = encodeOpaque("graph-v1:", cursor)
	} else {
		result.SyncCursor = encodeOpaque("graph-v1:", graphCursor{Deltas: cursor.Deltas, Complete: true})
	}
	return result, nil
}

func (c *Client) graphMove(ctx context.Context, token, id, destination string) (string, error) {
	var moved graphMessage
	if err := c.apiJSON(ctx, token, http.MethodPost, graphPath(id)+"/move", map[string]string{"destinationId": destination}, &moved); err != nil {
		return "", err
	}
	if moved.ID == "" {
		return "", ErrNotFound
	}
	return moved.ID, nil
}

func graphRecipients(input []Address) []graphAddress {
	result := make([]graphAddress, 0, len(input))
	for _, address := range input {
		result = append(result, graphAddress{EmailAddress: address})
	}
	return result
}

func (c *Client) graphComposeDraft(ctx context.Context, token, id string, input Submission) (string, string, error) {
	created := id == ""
	if created && input.ReplyToProviderMessageID == "" && input.ForwardOfProviderMessageID == "" {
		var draft graphMessage
		if err := c.apiJSON(ctx, token, http.MethodPost, "/me/messages", graphDraftFields(input), &draft); err != nil {
			return "", "", err
		}
		if draft.ID == "" {
			return "", "", ErrNotFound
		}
		id = draft.ID
	} else if created {
		action, source := "createReply", input.ReplyToProviderMessageID
		if source == "" {
			action, source = "createForward", input.ForwardOfProviderMessageID
		}
		var draft graphMessage
		if err := c.apiJSON(ctx, token, http.MethodPost, graphPath(source)+"/"+action, map[string]any{}, &draft); err != nil {
			return "", "", err
		}
		id = draft.ID
		if id == "" {
			return "", "", ErrNotFound
		}
		bodyIncluded := input.ReplyBodyIncluded
		if action == "createForward" {
			bodyIncluded = input.ForwardBodyIncluded
		}
		if !bodyIncluded {
			if strings.EqualFold(draft.Body.ContentType, "html") {
				if input.HTML == "" {
					input.HTML = htmlText(input.Text)
				}
				input.HTML += "<br><br>" + draft.Body.Content
			} else if draft.Body.Content != "" {
				input.Text += "\n\n" + draft.Body.Content
			}
		}
	}
	prepared := false
	defer func() {
		if created && !prepared && ctx.Err() == nil {
			_ = c.apiJSON(ctx, token, http.MethodDelete, graphPath(id), nil, nil)
		}
	}()
	if !created || input.ReplyToProviderMessageID != "" || input.ForwardOfProviderMessageID != "" {
		if err := c.apiJSON(ctx, token, http.MethodPatch, graphPath(id), graphDraftFields(input), nil); err != nil {
			return "", "", err
		}
	}
	path := graphPath(id) + "/attachments"
	if !created && input.RetainedProviderAttachmentIDs != nil {
		attachments, err := c.graphAttachments(ctx, token, id)
		if err != nil {
			return "", "", err
		}
		for _, attachment := range attachments {
			if slices.Contains(input.RetainedProviderAttachmentIDs, attachment.ProviderAttachmentID) {
				continue
			}
			if err := c.apiJSON(ctx, token, http.MethodDelete, path+"/"+url.PathEscape(attachment.ProviderAttachmentID), nil, nil); err != nil && !errors.Is(err, ErrNotFound) {
				return "", "", err
			}
		}
	}
	for _, attachment := range input.Attachments {
		if err := c.graphAddAttachment(ctx, token, path, attachment); err != nil {
			return "", "", err
		}
	}
	prepared = true
	return id, input.InternetMessageID, nil
}

func graphDraftFields(input Submission) map[string]any {
	bodyType, body := "Text", input.Text
	if input.HTML != "" {
		bodyType, body = "HTML", input.HTML
	}
	return map[string]any{"subject": input.Subject, "from": graphAddress{EmailAddress: input.Identity}, "body": map[string]string{"contentType": bodyType, "content": body}, "toRecipients": graphRecipients(input.To), "ccRecipients": graphRecipients(input.CC), "bccRecipients": graphRecipients(input.BCC)}
}

const graphSimpleAttachmentLimit = 3 << 20
const graphUploadChunkSize = 10 * 320 * 1024

func graphAttachmentData(attachment Attachment) ([]byte, error) {
	stream, err := openAttachment(attachment)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	data, err := readLimited(stream, MaxOriginalBytes)
	if err == nil && attachment.Size != int64(len(data)) {
		return nil, errors.New("mail attachment size changed before submission")
	}
	return data, err
}

func graphAttachmentInput(attachment Attachment, data []byte) map[string]any {
	return (graphAttachment{OutlookType: "#microsoft.graph.fileAttachment", Name: attachment.FileName, ContentType: attachment.ContentType, ContentID: attachment.ContentID, IsInline: attachment.Inline, ContentBytes: base64.StdEncoding.EncodeToString(data)}).apiInput()
}

func (c *Client) graphAddAttachment(ctx context.Context, token, path string, attachment Attachment) error {
	data, err := graphAttachmentData(attachment)
	if err != nil {
		return err
	}
	if len(data) < graphSimpleAttachmentLimit {
		return c.apiJSON(ctx, token, http.MethodPost, path, graphAttachmentInput(attachment, data), nil)
	}
	item := map[string]any{"attachmentType": "file", "name": attachment.FileName, "size": attachment.Size, "contentType": attachment.ContentType, "isInline": attachment.Inline}
	if attachment.ContentID != "" {
		item["contentId"] = attachment.ContentID
	}
	var session struct{ UploadURL string }
	if err := c.apiJSON(ctx, token, http.MethodPost, path+"/createUploadSession", map[string]any{"AttachmentItem": item}, &session); err != nil {
		return err
	}
	endpoint, err := url.Parse(session.UploadURL)
	if err != nil || endpoint.Scheme != "https" || endpoint.User != nil || endpoint.Fragment != "" || endpoint.Hostname() == "" {
		return errors.New("invalid Microsoft attachment upload URL")
	}
	for offset := 0; offset < len(data); offset += graphUploadChunkSize {
		end := min(offset+graphUploadChunkSize, len(data))
		request, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint.String(), bytes.NewReader(data[offset:end]))
		if err != nil {
			return errors.New("invalid Microsoft attachment upload URL")
		}
		request.Header.Set("Content-Type", "application/octet-stream")
		request.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, end-1, len(data)))
		response, err := c.http.Do(request)
		if err != nil {
			return protocolError(ctx, "Microsoft attachment upload", err)
		}
		response.Body.Close()
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return &providerHTTPError{code: response.StatusCode}
		}
	}
	return nil
}

func (a graphAttachment) apiInput() map[string]any {
	input := map[string]any{"@odata.type": a.OutlookType, "name": a.Name, "contentType": a.ContentType, "isInline": a.IsInline, "contentBytes": a.ContentBytes}
	if a.ContentID != "" {
		input["contentId"] = a.ContentID
	}
	return input
}
