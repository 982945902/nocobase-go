package cliclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

const fileTimeout = 30 * time.Minute

func requestText(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	data, _ := json.Marshal(value)
	return string(data)
}

func pathValue(value any) string {
	return strings.ReplaceAll(url.QueryEscape(requestText(value)), "+", "%20")
}

func fillRequest(cmd *command, call *call) (string, map[string]any, *failure) {
	path := cmd.Path
	query := make(url.Values)
	for i, p := range cmd.Parameters {
		value, present := call.values[i]
		if !present {
			continue
		}
		switch p.In {
		case "path":
			path = strings.Replace(path, "{"+p.Field+"}", pathValue(value), 1)
		case "query":
			if list, ok := value.([]any); ok {
				for _, item := range list {
					query.Add(p.Field, requestText(item))
				}
			} else {
				query.Add(p.Field, requestText(value))
			}
		case "body":
			call.fields[p.Field] = value
		case "file":
			if files, ok := value.([]localFile); ok {
				call.fields[p.Field] = files
			}
		}
	}
	if strings.ContainsAny(path, "{}") {
		return "", nil, usage("The request has an unfilled path parameter.")
	}
	if encoded := query.Encode(); encoded != "" {
		if strings.Contains(path, "?") {
			path += "&" + encoded
		} else {
			path += "?" + encoded
		}
	}
	return path, call.fields, nil
}

func (c *client) business(s *session, cmd *command, args []string) int {
	name := commandName(cmd.ID)
	if c.flags.help {
		help := c.commandHelp(cmd)
		if c.flags.json && cmd.Idempotency != nil {
			return c.showResult(name, answer{Data: map[string]any{"help": help}, Meta: map[string]any{"requestStatus": "not-sent"}}, "", false)
		}
		return c.showText(help)
	}
	call, err := c.parseCall(cmd, args)
	if err != nil {
		if cmd.Idempotency != nil {
			markOutcome(err, "", "not-sent")
		}
		return c.showError(name, err)
	}
	result, err := c.execute(s, cmd, call)
	if err != nil {
		return c.showError(name, err)
	}
	var text string
	if !c.flags.json && !c.flags.quiet {
		text = renderAnswer(cmd, result)
	}
	return c.showResult(name, result, text, call.dry || result.Meta["dryRun"] == true && cmd.Idempotency != nil)
}

func markOutcome(err *failure, key, state string) {
	if err.Details == nil {
		err.Details = make(map[string]any)
	}
	err.Details["requestStatus"] = state
	if key != "" {
		err.Details["operationKey"] = key
	}
	if state == "not-sent" {
		err.Message += " The business request was not sent."
	} else {
		err.Message += " The server may have executed the operation. Query its status before retrying with the original key, parameters and file; a new invocation without the original key is a new operation. Retry only within the server deduplication window."
	}
}

func (c *client) execute(s *session, cmd *command, call *call) (result answer, failure *failure) {
	op := cmd.Idempotency
	state := "not-sent"
	var before func()
	if op != nil {
		defer func() {
			if failure != nil {
				markOutcome(failure, call.operationKey, state)
			}
		}()
		dry := call.dry
		for i, p := range cmd.Parameters {
			if p.Name == "dry-run" && call.values[i] == true {
				dry = true
			}
		}
		if dry {
			meta := map[string]any{"dryRun": true, "requestStatus": state, "message": "Dry run: no request was sent; no operation key was generated."}
			if call.operationKey != "" {
				meta["operationKey"] = call.operationKey
			}
			return answer{Meta: meta}, nil
		}
	}
	if cmd.Confirm != "" {
		if err := c.confirm(cmd.Confirm); err != nil {
			return answer{}, err
		}
	}
	if cmd.ReadBinding != nil {
		if err := c.readBinding(s, cmd, call); err != nil {
			return answer{}, err
		}
	}
	if op != nil && call.operationKey == "" {
		key, err := uuid.NewRandom()
		if err != nil {
			return answer{}, fail("UNEXPECTED", "Could not generate an operation key.", exitGeneral)
		}
		call.operationKey = fmt.Sprintf("%d.%s", time.Now().UnixMilli(), key)
	}
	if op != nil {
		before = func() {
			fmt.Fprintln(c.Err, "Operation key: "+call.operationKey)
			state = "unknown"
		}
	}
	uploads, err := c.uploadFiles(s, cmd, call)
	if len(uploads) != 0 {
		defer func() {
			if failure != nil {
				cleanup := *c
				cleanup.ctx = context.WithoutCancel(c.ctx)
				for _, upload := range uploads {
					_, _ = cleanup.sessionRequest(s, "DELETE", strings.TrimRight(upload.path, "/")+"/"+pathValue(upload.id), nil, false)
				}
			}
		}()
	}
	if err != nil {
		return answer{}, err
	}
	route, fields, err := fillRequest(cmd, call)
	if err != nil {
		return answer{}, err
	}
	if call.ticket != nil {
		for _, p := range cmd.Parameters {
			if p.Ticket != nil && p.Ticket.Optional {
				fields[p.Field] = call.ticket.name
				break
			}
		}
	}
	target, err := requestURL(s.server, route, false)
	if err != nil {
		return answer{}, err
	}
	headers := s.headers()
	headers.Set("Accept", "application/json")
	if op != nil {
		headers.Set(op.Header, call.operationKey)
	}
	if cmd.Output.Kind == "download" {
		headers.Set("Accept", "*/*")
	}
	var body io.Reader
	length, timeout := int64(-1), 120*time.Second
	multipartBody := cmd.Body != nil && cmd.Body.Media == "multipart/form-data"
	for _, p := range cmd.Parameters {
		if p.Changed != nil && fields[p.Field] != nil {
			multipartBody = true
		}
	}
	switch {
	case multipartBody:
		reader, media, size, err := multipartReader(fields)
		if err != nil {
			return answer{}, err
		}
		defer reader.Close()
		body, length, timeout = reader, size, fileTimeout
		headers.Set("Content-Type", media)
	case cmd.Body != nil:
		body = jsonReader(fields)
		headers.Set("Content-Type", "application/json")
	}
	if cmd.Output.Kind == "download" {
		timeout = fileTimeout
	}
	res, done, err := c.send(cmd.Method, target, headers, body, length, timeout, op != nil, before)
	if err != nil {
		return answer{}, err
	}
	defer done()
	if cmd.Output.Kind == "download" && res.StatusCode >= 200 && res.StatusCode < 300 {
		result, err = saveDownload(res, c.Cwd, call.out)
		if err != nil {
			return answer{}, err
		}
	} else {
		var raw []byte
		var capture *[]byte
		if !c.flags.json && !c.flags.quiet && call.ticket == nil {
			capture = &raw
		}
		decoded, err := c.readWireResponse(res, op != nil, capture)
		if err != nil {
			if err.httpStatus != 0 && (res.StatusCode < 300 || res.StatusCode >= 400) {
				state = "responded"
			}
			return answer{}, err
		}
		object, _ := decoded.(map[string]any)
		data, hasData := object["data"]
		if op != nil && res.StatusCode != http.StatusNoContent && !hasData {
			return answer{}, fail("UNEXPECTED_RESPONSE", "The server returned no API result; the request outcome is unknown.", exitGeneral)
		}
		meta, _ := object["meta"].(map[string]any)
		result = answer{Data: data, Meta: meta}
		if len(raw) != 0 && textOf(meta["message"]) == "" {
			switch data := data.(type) {
			case map[string]any:
				result.fieldOrder = responseFieldOrder(raw)
			case []any:
				if len(cmd.Output.Columns) == 0 && len(data) != 0 {
					if _, object := data[0].(map[string]any); object {
						result.fieldOrder = responseFieldOrder(raw)
					}
				}
			}
		}
	}
	if op != nil {
		if result.Meta == nil {
			result.Meta = make(map[string]any)
		}
		result.Meta["operationKey"], result.Meta["requestStatus"] = call.operationKey, "responded"
	}
	if call.ticket != nil {
		return c.uploadTicket(s, result.Data, *call.ticket)
	}
	return result, nil
}

func (c *client) readBinding(s *session, cmd *command, call *call) *failure {
	binding := cmd.ReadBinding
	route := binding.Path
	for target, source := range binding.Params {
		for i, p := range cmd.Parameters {
			if value, ok := call.values[i]; ok && p.Field == source && p.In == "path" {
				route = strings.Replace(route, "{"+target+"}", pathValue(value), 1)
				break
			}
		}
	}
	if strings.ContainsAny(route, "{}") {
		return usage("The read-binding request has an unfilled path parameter.")
	}
	decoded, err := c.sessionRequest(s, "GET", route, nil, false)
	if err != nil {
		return err
	}
	value := valueAt(decoded, binding.ResponseField)
	if value == nil || value == "" {
		return fail("READ_BINDING_MISSING", "There is no current value for this decision; the resource may be missing or expired. Refresh it before deciding.", exitValidation)
	}
	call.fields[binding.BodyField] = value
	return nil
}

type uploadedFile struct{ path, id string }

func (c *client) uploadFiles(s *session, cmd *command, call *call) ([]uploadedFile, *failure) {
	var uploaded []uploadedFile
	for i, p := range cmd.Parameters {
		files := call.uploads[i]
		if len(files) == 0 {
			continue
		}
		spec := p.Upload
		target, err := requestURL(s.server, spec.Path, false)
		if err != nil {
			return uploaded, err
		}
		var ids []string
		for _, file := range files {
			id, err := c.uploadFile(s, target, spec, file)
			if err != nil {
				return uploaded, err
			}
			uploaded = append(uploaded, uploadedFile{spec.Path, id})
			ids = append(ids, id)
		}
		if spec.Multiple {
			items := make([]any, len(ids))
			for i, id := range ids {
				items[i] = id
			}
			call.fields[p.Field] = items
		} else {
			call.fields[p.Field] = ids[0]
		}
	}
	return uploaded, nil
}

func (c *client) uploadFile(s *session, target *url.URL, spec *uploadSpec, file localFile) (string, *failure) {
	body, media, length, err := multipartReader(map[string]any{spec.Part: file})
	if err != nil {
		return "", err
	}
	defer body.Close()
	headers := s.headers()
	headers.Set("Accept", "application/json")
	headers.Set("Content-Type", media)
	res, done, err := c.send(spec.Method, target, headers, body, length, fileTimeout, false, nil)
	if err != nil {
		return "", err
	}
	defer done()
	decoded, err := c.readResponse(res, false)
	if err != nil {
		return "", err
	}
	id := textOf(valueAt(decoded, "data.id"))
	if id == "" {
		return "", fail("UPLOAD_FAILED", fmt.Sprintf("%s answered no id for %s.", spec.Path, file.name), exitGeneral)
	}
	return id, nil
}

func (c *client) uploadTicket(s *session, data any, file localFile) (answer, *failure) {
	route, method, message := textOf(valueAt(data, "url")), textOf(valueAt(data, "method")), textOf(valueAt(data, "message"))
	provided, ok := valueAt(data, "headers").(map[string]any)
	if route == "" || (method != "POST" && method != "PUT") || !ok {
		return answer{}, fail("UPLOAD_FAILED", "The server answered no upload ticket.", exitGeneral)
	}
	target, err := requestURL(s.server, route, true)
	if err != nil {
		return answer{}, err
	}
	headers := make(http.Header)
	headers.Set("Accept", "application/json")
	headers.Set("Content-Type", "application/gzip")
	headers.Set("Content-Disposition", "attachment; filename*=UTF-8''"+pathValue(file.name))
	for key, value := range provided {
		text, ok := value.(string)
		if !ok {
			return answer{}, fail("UPLOAD_FAILED", "The server answered an invalid upload ticket.", exitGeneral)
		}
		headers.Set(key, text)
	}
	stream, openErr := os.Open(file.path)
	if openErr != nil {
		return answer{}, usage("Could not open %s.", file.path)
	}
	defer stream.Close()
	res, done, err := c.send(method, target, headers, stream, file.size, fileTimeout, true, nil)
	if err != nil {
		return answer{}, err
	}
	defer done()
	decoded, err := c.readResponse(res, false)
	if err != nil {
		return answer{}, err
	}
	result := answer{Data: decoded}
	if object, ok := decoded.(map[string]any); ok {
		if data, ok := object["data"]; ok {
			result.Data = data
		}
	}
	if actual, ok := valueAt(decoded, "meta.message").(string); ok {
		message = actual
	}
	if message != "" {
		result.Meta = map[string]any{"message": message}
	}
	return result, nil
}

type multipartSegment struct {
	head []byte
	file localFile
}

// Build multipart framing and its length without reading file contents. Files then stream through the request body.
func multipartReader(fields map[string]any) (io.ReadCloser, string, int64, *failure) {
	var buffer bytes.Buffer
	form := multipart.NewWriter(&buffer)
	var segments []multipartSegment
	length := int64(0)
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		value := fields[key]
		items := []any{value}
		if files, ok := value.([]localFile); ok {
			items = make([]any, 0, len(files))
			for _, file := range files {
				items = append(items, file)
			}
		} else if list, ok := value.([]any); ok {
			items = list
		}
		for _, item := range items {
			switch value := item.(type) {
			case nil:
			case localFile:
				media := mime.TypeByExtension(strings.ToLower(filepath.Ext(value.name)))
				if media == "" {
					media = "application/octet-stream"
				}
				header := make(textproto.MIMEHeader)
				escape := strings.NewReplacer("\r", "%0D", "\n", "%0A", `"`, "%22")
				header.Set("Content-Disposition", `form-data; name="`+escape.Replace(key)+`"; filename="`+escape.Replace(value.name)+`"`)
				header.Set("Content-Type", media)
				if _, err := form.CreatePart(header); err != nil {
					return nil, "", 0, fail("INVALID_REQUEST", "Could not create multipart body.", exitValidation)
				}
				segments = append(segments, multipartSegment{head: slices.Clone(buffer.Bytes()), file: value})
				length += int64(buffer.Len()) + value.size
				buffer.Reset()
			default:
				if strings.ContainsAny(key, "\r\n") {
					return nil, "", 0, usage("Invalid multipart field name.")
				}
				if err := form.WriteField(key, requestText(value)); err != nil {
					return nil, "", 0, fail("INVALID_REQUEST", "Could not create multipart body.", exitValidation)
				}
			}
		}
	}
	if err := form.Close(); err != nil {
		return nil, "", 0, fail("INVALID_REQUEST", "Could not finish multipart body.", exitValidation)
	}
	segments = append(segments, multipartSegment{head: buffer.Bytes()})
	length += int64(buffer.Len())
	reader, writer := io.Pipe()
	go func() {
		var err error
		defer func() { writer.CloseWithError(err) }()
		for _, segment := range segments {
			if _, err = writer.Write(segment.head); err != nil {
				return
			}
			if segment.file.path == "" {
				continue
			}
			var file *os.File
			file, err = os.Open(segment.file.path)
			if err != nil {
				return
			}
			_, err = io.CopyN(writer, file, segment.file.size)
			file.Close()
			if err != nil {
				return
			}
		}
	}()
	return reader, form.FormDataContentType(), length, nil
}
