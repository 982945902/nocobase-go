package mailtransport

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

type imapLocator struct {
	Folder      string   `json:"folder"`
	UIDValidity string   `json:"uidValidity"`
	UID         imap.UID `json:"uid"`
}

type attachmentLocator struct {
	imapLocator
	Attachment int `json:"attachment"`
}

type imapCheckpoint struct {
	UIDValidity uint32   `json:"uidValidity"`
	UIDNext     imap.UID `json:"uidNext"`
}

type imapPageCursor struct {
	Folders     []string                  `json:"scope,omitempty"`
	Index       int                       `json:"index,omitempty"`
	Before      imap.UID                  `json:"before,omitempty"`
	Baseline    map[string]imapCheckpoint `json:"baseline,omitempty"`
	Checkpoints map[string]imapCheckpoint `json:"folders"`
	Changes     bool                      `json:"changes,omitempty"`
	Complete    bool                      `json:"complete,omitempty"`
}

func encodeOpaque(prefix string, value any) string {
	data, _ := json.Marshal(value)
	return prefix + base64.RawURLEncoding.EncodeToString(data)
}

func decodeOpaque(value, prefix string, target any) bool {
	encoded, ok := strings.CutPrefix(value, prefix)
	if !ok || len(encoded) > 4<<20 {
		return false
	}
	data, err := base64.RawURLEncoding.DecodeString(encoded)
	return err == nil && json.Unmarshal(data, target) == nil
}

func parseLocator(id string) (imapLocator, error) {
	var locator imapLocator
	if !decodeOpaque(id, "imap:", &locator) || !locator.valid() {
		return locator, ErrNotFound
	}
	return locator, nil
}

func (l imapLocator) valid() bool {
	validity, err := strconv.ParseUint(l.UIDValidity, 10, 32)
	return l.Folder != "" && l.UID != 0 && err == nil && validity != 0
}

func locate(folder string, validity uint32, uid imap.UID) imapLocator {
	return imapLocator{Folder: folder, UIDValidity: strconv.FormatUint(uint64(validity), 10), UID: uid}
}

func (l imapLocator) id() string { return encodeOpaque("imap:", l) }

func (c *Client) imapAccount(ctx context.Context, account Account) (*imapclient.Client, func(), error) {
	credential, err := c.credential(ctx, account)
	if err != nil {
		return nil, nil, err
	}
	return c.openIMAP(ctx, credential)
}

func folderType(name string, attrs []imap.MailboxAttr) string {
	for _, attr := range attrs {
		switch strings.ToLower(string(attr)) {
		case `\sent`:
			return "sent"
		case `\drafts`:
			return "drafts"
		case `\trash`:
			return "trash"
		case `\junk`:
			return "junk"
		case `\inbox`:
			return "inbox"
		case `\archive`:
			return "archive"
		}
	}
	leaf := strings.ToLower(strings.TrimSpace(name))
	if i := strings.LastIndexAny(leaf, `\/.:>`); i >= 0 {
		leaf = leaf[i+1:]
	}
	switch leaf {
	case "inbox":
		return "inbox"
	case "sent", "sent items", "sent mail", "sent messages":
		return "sent"
	case "draft", "drafts", "draft messages":
		return "drafts"
	case "deleted", "deleted items", "trash", "deleted messages", "bin":
		return "trash"
	case "junk", "spam", "junk email", "bulk mail":
		return "junk"
	case "archive", "archived":
		return "archive"
	}
	return "custom"
}

func imapFolders(conn *imapclient.Client) ([]Folder, error) {
	options := &imap.ListOptions{ReturnSpecialUse: conn.Caps().Has(imap.CapSpecialUse)}
	list, err := conn.List("", "*", options).Collect()
	if err != nil {
		return nil, err
	}
	folders := make([]Folder, 0, len(list))
	for _, item := range list {
		if slices.Contains(item.Attrs, imap.MailboxAttrNoSelect) || slices.Contains(item.Attrs, imap.MailboxAttrNonExistent) {
			continue
		}
		folders = append(folders, Folder{ProviderFolderID: item.Mailbox, Name: item.Mailbox, Kind: "folder", Type: folderType(item.Mailbox, item.Attrs)})
	}
	return folders, nil
}

func (c *Client) imapListFolders(ctx context.Context, account Account) ([]Folder, error) {
	conn, closeConn, err := c.imapAccount(ctx, account)
	if err != nil {
		return nil, err
	}
	defer closeConn()
	result, err := imapFolders(conn)
	return result, protocolError(ctx, "IMAP", err)
}

func (c *Client) imapList(ctx context.Context, account Account, options ListOptions, changes bool) (Page, error) {
	page := Page{Messages: []Message{}, DeletedProviderMessageIDs: []string{}}
	var cursor imapPageCursor
	if options.Cursor != "" && !decodeOpaque(options.Cursor, "imap-v1:", &cursor) {
		return page, ErrInvalidCursor
	}
	if cursor.Index < 0 || cursor.Index > len(cursor.Folders) || (cursor.Complete && !changes) {
		return page, ErrInvalidCursor
	}
	conn, closeConn, err := c.imapAccount(ctx, account)
	if err != nil {
		return page, err
	}
	defer closeConn()
	if cursor.Complete || options.Cursor == "" {
		scopes := slices.Clone(options.FolderIDs)
		if len(scopes) == 0 {
			folders, err := imapFolders(conn)
			if err != nil {
				return page, protocolError(ctx, "IMAP", err)
			}
			for _, folder := range folders {
				scopes = append(scopes, folder.ProviderFolderID)
			}
		}
		slices.Sort(scopes)
		scopes = slices.Compact(scopes)
		cursor = imapPageCursor{Folders: scopes, Baseline: cursor.Checkpoints, Checkpoints: make(map[string]imapCheckpoint), Changes: changes}
	} else if cursor.Changes != changes || cursor.Checkpoints == nil {
		return page, ErrInvalidCursor
	}
	var receivedAfter time.Time
	if options.ReceivedAfter != "" {
		receivedAfter, err = time.Parse(time.RFC3339, options.ReceivedAfter)
		if err != nil {
			return page, ErrInvalidCursor
		}
	}
	remaining := pageLimit(options.Limit)
	windows := 16
	for cursor.Index < len(cursor.Folders) && remaining > 0 && windows > 0 {
		folder := cursor.Folders[cursor.Index]
		selected, err := conn.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait()
		if err != nil {
			return page, protocolError(ctx, "IMAP", err)
		}
		checkpoint, started := cursor.Checkpoints[folder]
		if !started || checkpoint.UIDValidity != selected.UIDValidity {
			checkpoint = imapCheckpoint{UIDValidity: selected.UIDValidity, UIDNext: selected.UIDNext}
			cursor.Checkpoints[folder] = checkpoint
			cursor.Before = selected.UIDNext
		}
		start := imap.UID(1)
		if base := cursor.Baseline[folder]; changes && base.UIDValidity == selected.UIDValidity && base.UIDNext > 0 {
			start = base.UIDNext
		}
		for cursor.Before > start && remaining > 0 && windows > 0 {
			windows--
			const windowSize = 1024
			lower := start
			if cursor.Before-start > windowSize {
				lower = cursor.Before - windowSize
			}
			var uidSet imap.UIDSet
			uidSet.AddRange(lower, cursor.Before-1)
			result, err := conn.UIDSearch(&imap.SearchCriteria{UID: []imap.UIDSet{uidSet}, Since: receivedAfter}, nil).Wait()
			if err != nil {
				return page, protocolError(ctx, "IMAP", err)
			}
			ids := result.AllUIDs()
			slices.Sort(ids)
			for i := len(ids) - 1; i >= 0 && remaining > 0; i-- {
				uid := ids[i]
				if uid < lower || uid >= cursor.Before {
					continue
				}
				message, _, err := imapFetch(conn, locate(folder, selected.UIDValidity, uid), false)
				if err != nil && !errors.Is(err, ErrNotFound) {
					return page, protocolError(ctx, "IMAP", err)
				}
				if err == nil && (receivedAfter.IsZero() || message.ReceivedAt >= iso(receivedAfter)) {
					page.Messages = append(page.Messages, message)
				}
				cursor.Before = uid
				remaining--
			}
			if remaining > 0 {
				cursor.Before = lower
			}
		}
		if cursor.Before > start {
			break
		}
		cursor.Index++
		cursor.Before = 0
	}
	if cursor.Index < len(cursor.Folders) {
		page.NextCursor = encodeOpaque("imap-v1:", cursor)
	} else {
		if changes {
			if err := imapReconcile(conn, cursor.Checkpoints, options.KnownProviderMessageIDs, &page); err != nil {
				return page, protocolError(ctx, "IMAP", err)
			}
		}
		page.SyncCursor = encodeOpaque("imap-v1:", imapPageCursor{Checkpoints: cursor.Checkpoints, Complete: true})
	}
	return page, nil
}

func imapReconcile(conn *imapclient.Client, checkpoints map[string]imapCheckpoint, ids []string, page *Page) error {
	known := make(map[string][]imapLocator)
	for _, id := range ids {
		l, err := parseLocator(id)
		if err == nil {
			known[l.Folder] = append(known[l.Folder], l)
		}
	}
	for folder, locators := range known {
		checkpoint, ok := checkpoints[folder]
		if !ok {
			continue
		}
		selected, err := conn.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait()
		if err != nil {
			return err
		}
		if selected.UIDValidity != checkpoint.UIDValidity {
			continue
		}
		validity := strconv.FormatUint(uint64(selected.UIDValidity), 10)
		for locators := range slices.Chunk(locators, 256) {
			var query imap.UIDSet
			for _, locator := range locators {
				if locator.UIDValidity == validity {
					query.AddNum(locator.UID)
				}
			}
			present := make(map[imap.UID]bool, len(locators))
			if len(query) > 0 {
				batch, err := conn.Fetch(query, &imap.FetchOptions{UID: true, Flags: true}).Collect()
				if err != nil {
					return err
				}
				for _, item := range batch {
					if !query.Contains(item.UID) || slices.Contains(item.Flags, imap.FlagDeleted) {
						continue
					}
					present[item.UID] = true
					page.FlagChanges = append(page.FlagChanges, FlagChange{
						ProviderMessageID: locate(folder, selected.UIDValidity, item.UID).id(),
						Read:              slices.Contains(item.Flags, imap.FlagSeen),
						Starred:           slices.Contains(item.Flags, imap.FlagFlagged),
						Draft:             slices.Contains(item.Flags, imap.FlagDraft),
					})
				}
			}
			for _, locator := range locators {
				if locator.UIDValidity != validity || !present[locator.UID] {
					page.DeletedProviderMessageIDs = append(page.DeletedProviderMessageIDs, locator.id())
				}
			}
		}
	}
	return nil
}

func selectLocator(conn *imapclient.Client, locator imapLocator, readOnly bool) error {
	selected, err := conn.Select(locator.Folder, &imap.SelectOptions{ReadOnly: readOnly}).Wait()
	if err != nil {
		return err
	}
	if strconv.FormatUint(uint64(selected.UIDValidity), 10) != locator.UIDValidity {
		return ErrStaleLocator
	}
	return nil
}

func imapFetch(conn *imapclient.Client, locator imapLocator, needOriginal bool) (Message, []byte, error) {
	out := emptyMessage()
	limit := int64(2 << 20)
	if needOriginal {
		limit = MaxOriginalBytes
	}
	section := &imap.FetchItemBodySection{Peek: true, Partial: &imap.SectionPartial{Size: limit + 1}}
	options := &imap.FetchOptions{UID: true, Flags: true, Envelope: true, RFC822Size: true, InternalDate: true, BodySection: []*imap.FetchItemBodySection{section}}
	if !needOriginal {
		options.BodyStructure = &imap.FetchItemBodyStructure{Extended: true}
	}
	command := conn.Fetch(imap.UIDSetNum(locator.UID), options)
	defer command.Close()
	for item := command.Next(); item != nil; item = command.Next() {
		row, raw, err := readIMAPFetch(item, section, limit+1)
		if err != nil {
			return out, nil, err
		}
		if row.UID != locator.UID || slices.Contains(row.Flags, imap.FlagDeleted) {
			continue
		}
		if err := command.Close(); err != nil {
			return out, nil, err
		}
		tooLarge := row.RFC822Size > limit || int64(len(raw)) > limit
		incomplete := len(raw) == 0 || row.RFC822Size > 0 && row.RFC822Size != int64(len(raw))
		if needOriginal {
			if tooLarge {
				return out, nil, ErrTooLarge
			}
			if incomplete {
				return out, nil, ErrNotFound
			}
			return out, raw, nil
		}
		if tooLarge || incomplete {
			out.ContentStatus = "deferred"
		} else {
			parsed, err := parseMIME(raw, false)
			if err == nil {
				out = parsed
				out.ContentStatus = "complete"
			} else {
				out.ContentStatus = "failed"
				out.ContentError = "Invalid message MIME"
			}
		}
		if out.ContentStatus != "complete" && row.Envelope != nil {
			env := row.Envelope
			out.Subject, out.SentAt = env.Subject, iso(env.Date)
			if env.MessageID != "" {
				out.InternetMessageID = "<" + strings.Trim(env.MessageID, "<>") + ">"
			}
			from := imapAddresses(env.From)
			if len(from) > 0 {
				out.From = &from[0]
			}
			out.To, out.CC, out.BCC, out.ReplyTo = imapAddresses(env.To), imapAddresses(env.Cc), imapAddresses(env.Bcc), imapAddresses(env.ReplyTo)
		}
		out.ProviderMessageID = locator.id()
		out.ProviderFolderIDs = []string{locator.Folder}
		out.ReceivedAt = iso(row.InternalDate)
		out.Size = row.RFC822Size
		out.Read = slices.Contains(row.Flags, imap.FlagSeen)
		out.Starred = slices.Contains(row.Flags, imap.FlagFlagged)
		out.Draft = slices.Contains(row.Flags, imap.FlagDraft) || folderType(locator.Folder, nil) == "drafts"
		if out.Draft {
			out.ProviderDraftID = out.ProviderMessageID
			out.ProviderDraftMessageID = out.ProviderMessageID
		}
		if row.BodyStructure != nil {
			parts, attachments := imapMessageParts(row.BodyStructure)
			out.Attachments = make([]Attachment, 0, len(attachments))
			for i, part := range attachments {
				out.Attachments = append(out.Attachments, part.metadata(locator, i))
			}
			if out.ContentStatus == "deferred" && len(parts) > 0 {
				remaining := limit
				out.ContentStatus = "complete"
				for _, part := range parts {
					data, err := readIMAPPart(conn, locator, part, remaining, true)
					if err != nil {
						out.ContentStatus = "deferred"
						break
					}
					remaining -= int64(len(data))
					switch part.structure.MediaType() {
					case "text/plain":
						out.Text = string(data)
					case "text/html":
						out.HTML = string(data)
					}
				}
				out.Preview = preview(out.Text)
			}
		} else {
			for i := range out.Attachments {
				out.Attachments[i].ProviderAttachmentID = encodeOpaque("imap-attachment:", attachmentLocator{imapLocator: locator, Attachment: i})
			}
		}
		return out, nil, nil
	}
	if err := command.Close(); err != nil {
		return out, nil, err
	}
	return out, nil, ErrNotFound
}

func readIMAPFetch(message *imapclient.FetchMessageData, section *imap.FetchItemBodySection, limit int64) (imapclient.FetchMessageBuffer, []byte, error) {
	var row imapclient.FetchMessageBuffer
	var raw []byte
	for item := message.Next(); item != nil; item = message.Next() {
		switch item := item.(type) {
		case imapclient.FetchItemDataUID:
			row.UID = item.UID
		case imapclient.FetchItemDataFlags:
			row.Flags = item.Flags
		case imapclient.FetchItemDataEnvelope:
			row.Envelope = item.Envelope
		case imapclient.FetchItemDataInternalDate:
			row.InternalDate = item.Time
		case imapclient.FetchItemDataRFC822Size:
			row.RFC822Size = item.Size
		case imapclient.FetchItemDataBodyStructure:
			row.BodyStructure = item.BodyStructure
		case imapclient.FetchItemDataBodySection:
			if section != nil && item.Literal != nil && item.MatchCommand(section) {
				data, err := io.ReadAll(io.LimitReader(item.Literal, limit))
				if err != nil {
					return row, nil, err
				}
				raw = data
			}
		}
	}
	return row, raw, nil
}

func imapAddresses(list []imap.Address) []Address {
	result := make([]Address, 0, len(list))
	for _, address := range list {
		if address.Mailbox != "" && address.Host != "" {
			result = append(result, Address{Address: address.Mailbox + "@" + address.Host, Name: address.Name})
		}
	}
	return result
}

func (c *Client) imapGet(ctx context.Context, account Account, id string, raw bool) (Message, []byte, error) {
	locator, err := parseLocator(id)
	if err != nil {
		return Message{}, nil, err
	}
	conn, closeConn, err := c.imapAccount(ctx, account)
	if err != nil {
		return Message{}, nil, err
	}
	defer closeConn()
	if err := selectLocator(conn, locator, true); err != nil {
		return Message{}, nil, protocolError(ctx, "IMAP", err)
	}
	message, body, err := imapFetch(conn, locator, raw)
	return message, body, protocolError(ctx, "IMAP", err)
}

func (c *Client) imapAttachment(ctx context.Context, account Account, id, attachmentID string) (Attachment, error) {
	locator, err := parseLocator(id)
	var attachment attachmentLocator
	if err != nil || !decodeOpaque(attachmentID, "imap-attachment:", &attachment) || attachment.imapLocator != locator || attachment.Attachment < 0 {
		return Attachment{}, ErrNotFound
	}
	conn, closeConn, err := c.imapAccount(ctx, account)
	if err != nil {
		return Attachment{}, err
	}
	defer closeConn()
	if err := selectLocator(conn, locator, true); err != nil {
		return Attachment{}, protocolError(ctx, "IMAP", err)
	}
	rows, err := conn.Fetch(imap.UIDSetNum(locator.UID), &imap.FetchOptions{UID: true, Flags: true, BodyStructure: &imap.FetchItemBodyStructure{Extended: true}}).Collect()
	if err != nil {
		return Attachment{}, protocolError(ctx, "IMAP", err)
	}
	for _, row := range rows {
		if row.UID != locator.UID || slices.Contains(row.Flags, imap.FlagDeleted) {
			continue
		}
		if row.BodyStructure != nil {
			_, parts := imapMessageParts(row.BodyStructure)
			if attachment.Attachment >= len(parts) {
				return Attachment{}, ErrNotFound
			}
			part := parts[attachment.Attachment]
			data, err := readIMAPPart(conn, locator, part, MaxOriginalBytes, false)
			if err != nil {
				return Attachment{}, protocolError(ctx, "IMAP", err)
			}
			result := part.metadata(locator, attachment.Attachment)
			result.Content, result.Size = data, int64(len(data))
			return result, nil
		}
		break
	}
	_, raw, err := imapFetch(conn, locator, true)
	if err != nil {
		return Attachment{}, protocolError(ctx, "IMAP", err)
	}
	parsed, err := parseMIME(raw, true)
	if err != nil || attachment.Attachment >= len(parsed.Attachments) {
		return Attachment{}, ErrNotFound
	}
	result := parsed.Attachments[attachment.Attachment]
	result.ProviderAttachmentID = attachmentID
	return result, nil
}

func (c *Client) specialFolder(conn *imapclient.Client, kind string) (string, error) {
	configured := map[string]string{"sent": c.config.SentFolder, "trash": c.config.TrashFolder, "drafts": c.config.DraftsFolder}[kind]
	folders, err := imapFolders(conn)
	if err != nil {
		return "", err
	}
	for _, folder := range folders {
		if configured == folder.ProviderFolderID || (configured == "" && folder.Type == kind) {
			return folder.ProviderFolderID, nil
		}
	}
	return "", ErrNotFound
}

func (c *Client) imapFlag(ctx context.Context, account Account, id string, flag imap.Flag, enabled bool) error {
	locator, err := parseLocator(id)
	if err != nil {
		return err
	}
	conn, closeConn, err := c.imapAccount(ctx, account)
	if err != nil {
		return err
	}
	defer closeConn()
	if err := selectLocator(conn, locator, false); err != nil {
		return protocolError(ctx, "IMAP", err)
	}
	return protocolError(ctx, "IMAP", storeFlag(conn, locator, flag, enabled))
}

func storeFlag(conn *imapclient.Client, locator imapLocator, flag imap.Flag, enabled bool) error {
	operation := imap.StoreFlagsDel
	if enabled {
		operation = imap.StoreFlagsAdd
	}
	return conn.Store(imap.UIDSetNum(locator.UID), &imap.StoreFlags{Op: operation, Silent: true, Flags: []imap.Flag{flag}}, nil).Close()
}

func (c *Client) imapMove(ctx context.Context, account Account, id, destination string) (string, error) {
	locator, err := parseLocator(id)
	if err != nil {
		return "", err
	}
	conn, closeConn, err := c.imapAccount(ctx, account)
	if err != nil {
		return "", err
	}
	defer closeConn()
	if destination == "" {
		destination, err = c.specialFolder(conn, "trash")
		if err != nil {
			return "", protocolError(ctx, "IMAP", err)
		}
	}
	if err := selectLocator(conn, locator, false); err != nil {
		return "", protocolError(ctx, "IMAP", err)
	}
	if destination == locator.Folder {
		return id, nil
	}
	caps := conn.Caps()
	if !caps.Has(imap.CapMove) && !caps.Has(imap.CapUIDPlus) {
		return "", ErrUnsupported
	}
	moved, err := conn.Move(imap.UIDSetNum(locator.UID), destination).Wait()
	if err != nil {
		return "", protocolError(ctx, "IMAP", err)
	}
	var ids []imap.UID
	if destinationUIDs, ok := moved.DestUIDs.(imap.UIDSet); ok {
		ids, _ = destinationUIDs.Nums()
	}
	if len(ids) == 1 && moved.UIDValidity != 0 {
		return locate(destination, moved.UIDValidity, ids[0]).id(), nil
	}
	// MOVE can succeed without UIDPLUS. Later synchronization identifies the new copy.
	return "", nil
}

func (c *Client) imapDelete(ctx context.Context, account Account, id string, permanently bool) error {
	if !permanently {
		_, err := c.imapMove(ctx, account, id, "")
		return err
	}
	locator, err := parseLocator(id)
	if err != nil {
		return err
	}
	conn, closeConn, err := c.imapAccount(ctx, account)
	if err != nil {
		return err
	}
	defer closeConn()
	return protocolError(ctx, "IMAP", deleteIMAPCopy(conn, locator))
}

func deleteIMAPCopy(conn *imapclient.Client, locator imapLocator) error {
	if !conn.Caps().Has(imap.CapUIDPlus) {
		return ErrUnsupported
	}
	if err := selectLocator(conn, locator, false); err != nil {
		return err
	}
	if err := storeFlag(conn, locator, imap.FlagDeleted, true); err != nil {
		return err
	}
	return conn.UIDExpunge(imap.UIDSetNum(locator.UID)).Close()
}

func imapAppend(conn *imapclient.Client, folder string, raw []byte, messageID string, flags ...imap.Flag) (imapLocator, error) {
	cmd := conn.Append(folder, int64(len(raw)), &imap.AppendOptions{Flags: flags, Time: time.Now()})
	if _, err := cmd.Write(raw); err != nil {
		return imapLocator{}, err
	}
	if err := cmd.Close(); err != nil {
		return imapLocator{}, err
	}
	result, err := cmd.Wait()
	if err != nil {
		return imapLocator{}, err
	}
	if result.UID != 0 && result.UIDValidity != 0 {
		return locate(folder, result.UIDValidity, result.UID), nil
	}
	selected, err := conn.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return imapLocator{}, err
	}
	search, err := conn.UIDSearch(&imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: messageID}}}, nil).Wait()
	if err != nil {
		return imapLocator{}, err
	}
	ids := search.AllUIDs()
	if len(ids) != 1 {
		return imapLocator{}, ErrNotFound
	}
	return locate(folder, selected.UIDValidity, ids[0]), nil
}
