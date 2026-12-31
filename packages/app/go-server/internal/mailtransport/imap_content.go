package mailtransport

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"mime/quotedprintable"
	"slices"
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message"
)

type imapPart struct {
	path      []int
	structure *imap.BodyStructureSinglePart
}

func imapMessageParts(structure imap.BodyStructure) (body, attachments []imapPart) {
	if structure == nil {
		return nil, nil
	}
	structure.Walk(func(path []int, node imap.BodyStructure) bool {
		part, ok := node.(*imap.BodyStructureSinglePart)
		if !ok {
			return true
		}
		mediaType := part.MediaType()
		isBody := mediaType == "text/plain" || mediaType == "text/html" || mediaType == "message/delivery-status"
		if disposition := part.Disposition(); disposition != nil && disposition.Value != "" && !strings.EqualFold(disposition.Value, "inline") {
			isBody = false
		}
		entry := imapPart{slices.Clone(path), part}
		if isBody {
			body = append(body, entry)
		} else {
			attachments = append(attachments, entry)
		}
		return false
	})
	return body, attachments
}

func (part imapPart) metadata(locator imapLocator, index int) Attachment {
	structure := part.structure
	name := structure.Filename()
	if name == "" {
		name = fmt.Sprintf("attachment-%d", index+1)
	}
	contentID := strings.Trim(structure.ID, " <>")
	disposition := structure.Disposition()
	return Attachment{
		ProviderAttachmentID: encodeOpaque("imap-attachment:", attachmentLocator{imapLocator: locator, Attachment: index}),
		FileName:             name, ContentType: structure.MediaType(), ContentID: contentID, Size: int64(structure.Size),
		Inline: contentID != "" || disposition != nil && strings.EqualFold(disposition.Value, "inline"),
	}
}

func readIMAPPart(conn *imapclient.Client, locator imapLocator, part imapPart, limit int64, text bool) ([]byte, error) {
	if int64(part.structure.Size) > limit {
		return nil, ErrTooLarge
	}
	section := &imap.FetchItemBodySection{Part: part.path, Peek: true, Partial: &imap.SectionPartial{Size: limit + 1}}
	command := conn.Fetch(imap.UIDSetNum(locator.UID), &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}})
	defer command.Close()
	for item := command.Next(); item != nil; item = command.Next() {
		row, data, err := readIMAPFetch(item, section, limit+1)
		if err != nil {
			return nil, err
		}
		if row.UID != locator.UID {
			continue
		}
		if err := command.Close(); err != nil {
			return nil, err
		}
		if int64(len(data)) > limit {
			return nil, ErrTooLarge
		}
		if data == nil {
			return nil, ErrNotFound
		}
		var reader io.Reader = bytes.NewReader(data)
		switch strings.ToLower(part.structure.Encoding) {
		case "base64":
			reader = base64.NewDecoder(base64.StdEncoding, reader)
		case "quoted-printable":
			reader = quotedprintable.NewReader(reader)
		default:
			if !text {
				return data, nil
			}
		}
		if text && message.CharsetReader != nil {
			charset := strings.ToLower(part.structure.Params["charset"])
			if charset != "" && charset != "utf-8" && charset != "us-ascii" {
				if decoded, err := message.CharsetReader(charset, reader); err == nil {
					reader = decoded
				}
			}
		}
		return readLimited(reader, limit)
	}
	if err := command.Close(); err != nil {
		return nil, err
	}
	return nil, ErrNotFound
}
