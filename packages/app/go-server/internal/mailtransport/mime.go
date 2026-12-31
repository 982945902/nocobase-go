package mailtransport

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"strconv"
	"strings"
	"time"

	message "github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset"
	messagemail "github.com/emersion/go-message/mail"
	messagetextproto "github.com/emersion/go-message/textproto"
)

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, ErrTooLarge
	}
	return data, nil
}

func parseMIME(raw []byte, keepContent bool) (Message, error) {
	out := emptyMessage()
	reader, err := messagemail.CreateReader(bytes.NewReader(raw))
	if err != nil && (reader == nil || !message.IsUnknownCharset(err)) {
		return out, err
	}
	defer reader.Close()
	header := reader.Header
	out.Subject, _ = header.Subject()
	out.InternetMessageID = header.Get("Message-ID")
	out.InReplyTo = header.Get("In-Reply-To")
	out.References = strings.Fields(header.Get("References"))
	if out.References == nil {
		out.References = []string{}
	}
	date, _ := header.Date()
	out.SentAt = iso(date)
	out.Size = int64(len(raw))
	from := mimeAddresses(header, "From")
	if len(from) > 0 {
		out.From = &from[0]
	}
	out.To = mimeAddresses(header, "To")
	out.CC = mimeAddresses(header, "Cc")
	out.BCC = mimeAddresses(header, "Bcc")
	out.ReplyTo = mimeAddresses(header, "Reply-To")
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil && (part == nil || !message.IsUnknownCharset(err)) {
			return out, err
		}
		mediaType, params, _ := mime.ParseMediaType(part.Header.Get("Content-Type"))
		disposition, dispositionParams, _ := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		contentID := strings.Trim(part.Header.Get("Content-ID"), " <>\t")
		attachmentHeader, isAttachment := part.Header.(*messagemail.AttachmentHeader)
		if !isAttachment && (mediaType == "text/html" || mediaType == "text/plain" || mediaType == "") && contentID == "" {
			content, err := readLimited(part.Body, MaxOriginalBytes)
			if err != nil {
				return out, err
			}
			if mediaType == "text/html" {
				out.HTML = string(content)
			} else {
				out.Text = string(content)
			}
			continue
		}
		filename := dispositionParams["filename"]
		if filename == "" {
			filename = params["name"]
		}
		if isAttachment {
			if value, _ := attachmentHeader.Filename(); value != "" {
				filename = value
			}
		}
		if filename == "" {
			filename = "attachment"
		}
		if mediaType == "" {
			mediaType = "application/octet-stream"
		}
		attachment := Attachment{ProviderAttachmentID: strconv.Itoa(len(out.Attachments)), FileName: filename, ContentType: mediaType, ContentID: contentID, Inline: disposition == "inline" || contentID != ""}
		if keepContent {
			content, err := readLimited(part.Body, MaxOriginalBytes)
			if err != nil {
				return out, err
			}
			attachment.Content = content
			attachment.Size = int64(len(content))
		} else {
			size, err := io.Copy(io.Discard, part.Body)
			if err != nil {
				return out, err
			}
			attachment.Size = size
		}
		out.Attachments = append(out.Attachments, attachment)
	}
	out.Preview = preview(out.Text)
	return out, nil
}

func preview(value string) string {
	value = strings.Join(strings.Fields(value), " ")
	for index := range value {
		if index >= 200 {
			return value[:index]
		}
	}
	return value
}

func mimeAddresses(header messagemail.Header, name string) []Address {
	list, _ := header.AddressList(name)
	addresses := make([]Address, 0, len(list))
	for _, address := range list {
		addresses = append(addresses, Address{Address: address.Address, Name: address.Name})
	}
	return addresses
}

func addressValid(address Address) bool {
	if strings.ContainsAny(address.Name+address.Address, "\r\n\x00") {
		return false
	}
	parsed, err := mail.ParseAddress(address.Address)
	return err == nil && parsed.Address == address.Address
}

func validateSubmission(input Submission) error {
	if !addressValid(input.Identity) {
		return errors.New("invalid mail sending identity")
	}
	for _, recipients := range [][]Address{input.To, input.CC, input.BCC} {
		for _, recipient := range recipients {
			if !addressValid(recipient) {
				return errors.New("invalid mail recipient")
			}
		}
	}
	for _, header := range []string{input.Subject, input.InternetMessageID, input.InReplyTo, strings.Join(input.References, " ")} {
		if strings.ContainsAny(header, "\r\n\x00") {
			return errors.New("invalid mail header")
		}
	}
	for _, attachment := range input.Attachments {
		if strings.ContainsAny(attachment.ContentID+attachment.FileName+attachment.ContentType, "\r\n\x00") || attachment.Size < 0 {
			return errors.New("invalid mail attachment")
		}
	}
	return nil
}

func compose(input Submission, includeBCC bool) ([]byte, string, error) {
	if err := validateSubmission(input); err != nil {
		return nil, "", err
	}
	var header messagemail.Header
	for key, addresses := range map[string][]Address{"From": {input.Identity}, "To": input.To, "Cc": input.CC, "Bcc": input.BCC} {
		if len(addresses) == 0 || (key == "Bcc" && !includeBCC) {
			continue
		}
		list := make([]*messagemail.Address, 0, len(addresses))
		for _, address := range addresses {
			list = append(list, &messagemail.Address{Address: address.Address, Name: address.Name})
		}
		header.SetAddressList(key, list)
	}
	header.SetSubject(input.Subject)
	header.SetDate(time.Now())
	if input.InternetMessageID == "" {
		_, domain, _ := strings.Cut(input.Identity.Address, "@")
		if err := header.GenerateMessageIDWithHostname(domain); err != nil {
			return nil, "", err
		}
	} else {
		header.SetMessageID(strings.Trim(input.InternetMessageID, " <>"))
	}
	if input.InReplyTo != "" {
		header.Set("In-Reply-To", input.InReplyTo)
	}
	if len(input.References) > 0 {
		header.Set("References", strings.Join(input.References, " "))
	}
	header.Set("MIME-Version", "1.0")
	result := &boundedBuffer{}
	root := multipart.NewWriter(result)
	header.SetContentType("multipart/mixed", map[string]string{"boundary": root.Boundary()})
	if err := messagetextproto.WriteHeader(result, header.Header.Header); err != nil {
		return nil, "", err
	}
	var inline, regular []Attachment
	for _, attachment := range input.Attachments {
		if attachment.Inline {
			inline = append(inline, attachment)
		} else {
			regular = append(regular, attachment)
		}
	}
	body := root
	if len(inline) != 0 {
		var err error
		body, err = nestedMultipart(root, "related")
		if err != nil {
			return nil, "", err
		}
	}
	if input.HTML != "" {
		alternative, err := nestedMultipart(body, "alternative")
		if err != nil {
			return nil, "", err
		}
		if err := writeTextPart(alternative, "text/plain", input.Text); err != nil {
			return nil, "", err
		}
		if err := writeTextPart(alternative, "text/html", input.HTML); err != nil {
			return nil, "", err
		}
		if err := alternative.Close(); err != nil {
			return nil, "", err
		}
	} else if err := writeTextPart(body, "text/plain", input.Text); err != nil {
		return nil, "", err
	}
	for _, attachment := range inline {
		if err := writeAttachment(body, attachment); err != nil {
			return nil, "", err
		}
	}
	if body != root {
		if err := body.Close(); err != nil {
			return nil, "", err
		}
	}
	for _, attachment := range regular {
		if err := writeAttachment(root, attachment); err != nil {
			return nil, "", err
		}
	}
	if err := root.Close(); err != nil {
		return nil, "", err
	}
	return result.Bytes(), header.Get("Message-ID"), nil
}

type boundedBuffer struct{ bytes.Buffer }

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if len(p) > MaxOriginalBytes-b.Len() {
		return 0, ErrTooLarge
	}
	return b.Buffer.Write(p)
}

func nestedMultipart(parent *multipart.Writer, subtype string) (*multipart.Writer, error) {
	// multipart.Writer accepts an existing boundary, so the header and nested writer share it.
	boundary := multipart.NewWriter(io.Discard).Boundary()
	part, err := parent.CreatePart(textproto.MIMEHeader{"Content-Type": {mime.FormatMediaType("multipart/"+subtype, map[string]string{"boundary": boundary})}})
	if err != nil {
		return nil, err
	}
	nested := multipart.NewWriter(part)
	if err := nested.SetBoundary(boundary); err != nil {
		return nil, err
	}
	return nested, nil
}

func writeTextPart(writer *multipart.Writer, mediaType, body string) error {
	part, err := writer.CreatePart(textproto.MIMEHeader{"Content-Type": {mediaType + "; charset=utf-8"}, "Content-Transfer-Encoding": {"quoted-printable"}})
	if err != nil {
		return err
	}
	encoder := quotedprintable.NewWriter(part)
	if _, err := io.WriteString(encoder, body); err != nil {
		return err
	}
	return encoder.Close()
}

func openAttachment(attachment Attachment) (io.ReadCloser, error) {
	if attachment.Open != nil {
		return attachment.Open()
	}
	return io.NopCloser(bytes.NewReader(attachment.Content)), nil
}

func writeAttachment(writer *multipart.Writer, attachment Attachment) error {
	mimeType := attachment.ContentType
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	if _, _, err := mime.ParseMediaType(mimeType); err != nil {
		return errors.New("invalid attachment content type")
	}
	disposition := "attachment"
	if attachment.Inline {
		disposition = "inline"
	}
	header := textproto.MIMEHeader{"Content-Type": {mimeType}, "Content-Disposition": {mime.FormatMediaType(disposition, map[string]string{"filename": attachment.FileName})}, "Content-Transfer-Encoding": {"base64"}}
	if attachment.ContentID != "" {
		header.Set("Content-ID", fmt.Sprintf("<%s>", strings.Trim(attachment.ContentID, "<>")))
	}
	part, err := writer.CreatePart(header)
	if err != nil {
		return err
	}
	stream, err := openAttachment(attachment)
	if err != nil {
		return err
	}
	defer stream.Close()
	var chunk [57]byte
	var encoded [78]byte
	encoded[76], encoded[77] = '\r', '\n'
	var size int64
	for {
		n, err := io.ReadFull(stream, chunk[:])
		size += int64(n)
		if size > attachment.Size {
			return errors.New("mail attachment size changed before submission")
		}
		if n > 0 {
			base64.StdEncoding.Encode(encoded[:76], chunk[:n])
			length := base64.StdEncoding.EncodedLen(n)
			encoded[length], encoded[length+1] = '\r', '\n'
			if _, writeErr := part.Write(encoded[:length+2]); writeErr != nil {
				return writeErr
			}
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			if size != attachment.Size {
				return errors.New("mail attachment size changed before submission")
			}
			return nil
		}
		if err != nil {
			return err
		}
	}
}
