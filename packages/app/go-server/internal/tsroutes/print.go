package tsroutes

import (

	"context"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/script"
	"nocobase.local/server/internal/templateprint"
)

type documentRequest struct {
	approval   *templateprint.Conversion
	rendered   []byte
	conversion string
	pdf        []byte
}

type formatterCall struct {
	Name   string   `json:"name"`
	Value  any      `json:"value,omitempty"`
	Args   []string `json:"args"`
	Number string   `json:"number,omitempty"`
}

type renderEvent struct {
	ID   string         `json:"id,omitempty"`
	Call *formatterCall `json:"call,omitempty"`
	XML  string         `json:"xml,omitempty"`
	err  error
}

// A render with JS formatters runs on a Go goroutine. Each formatter hands its
// arguments back to the VM, which calls the closure and resumes the same render.
// The VM invocation's context cancels a render even if the VM is interrupted.
type documentRender struct {
	owner          *serviceRuntime
	invocationDone <-chan struct{}
	ctx            context.Context
	cancel         context.CancelFunc
	events         chan renderEvent
	values         chan any
	approval       *templateprint.Conversion
	source         string
}

var documentRenders sync.Map // render ID -> *documentRender

func (s *serviceRuntime) documentCall(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
	var input struct {
		Name, Timezone, Source, Currency, Locale string
		Document                                 []byte
		Data, Output                             any
		Formatters                               []string
		ID, Number                               string
		Value                                    float64
	}
	if err := json.Unmarshal(payload, &input); err != nil {
		return nil, err
	}
	frame, _ := ctx.Value(frameKey{}).(*permissionFrame)
	granted := frame != nil && len(frame.issued) > 0 && frame.document.conversion == ""
	switch method {
	case "template.register":
		for _, name := range input.Formatters {
			if templateprint.Reserved(name) {
				return nil, errors.New("Reserved formatter name: " + name)
			}
		}
		return json.RawMessage(`null`), nil
	case "template.number":
		result, err := templateprint.FormatNumber(input.Value, input.Currency, input.Locale)
		if err != nil {
			return nil, err
		}
		return json.Marshal(result)
	case "template.date":
		if math.Abs(input.Value) > 8.64e15 || input.Timezone == "Local" || input.Timezone == "" {
			return nil, errors.New("invalid date or timezone")
		}
		zone, err := time.LoadLocation(input.Timezone)
		if err != nil {
			return nil, errors.New("invalid timezone")
		}
		return json.Marshal(time.UnixMilli(int64(input.Value)).In(zone).Format("2006 01 02 15 04 05"))
	case "template.xml":
		var conversion *templateprint.Conversion
		if granted {
			conversion = frame.document.approval
		}
		options := templateprint.RenderOptions{Data: preserveDocumentNulls(input.Data), Timezone: input.Timezone}
		return s.startDocumentRender(ctx, conversion, input.Source, options, input.Formatters)
	case "template.xml.next", "template.xml.cancel":
		value, found := documentRenders.Load(input.ID)
		if !found {
			break
		}
		render := value.(*documentRender)
		if render.owner != s || render.invocationDone != ctx.Done() {
			break
		}
		if method == "template.xml.cancel" {
			render.cancel()
			return json.RawMessage(`null`), nil
		}
		if input.Number != "" {
			number, err := strconv.ParseFloat(input.Number, 64)
			if err != nil {
				return nil, err
			}
			input.Output = number
		}
		select {
		case render.values <- input.Output:
			return render.reply()
		case <-render.ctx.Done():
			return nil, render.ctx.Err()
		}
	case "template.read":
		if asset := s.options.Templates[input.Name]; granted && len(asset) > 0 {
			approval, err := templateprint.NewConversion(asset)
			if err != nil {
				return nil, err
			}
			frame.document.approval = approval
			return json.Marshal(asset)
		}
	case "template.convert":
		if granted && frame.document.approval != nil {
			document, err := frame.document.approval.Document(input.Document)
			if err != nil {
				return nil, err
			}
			frame.document.approval = nil
			frame.document.rendered = document
			frame.document.conversion = uuid.NewString()
			return json.Marshal(frame.document.conversion)
		}
	}
	return nil, errors.New("document operation not granted")
}

// JSON decodes explicit null and a missing template value to the same Go nil.
// Mark the nulls in the owned input before resolving any paths.
func preserveDocumentNulls(value any) any {
	switch v := value.(type) {
	case nil:
		return templateprint.ExplicitNull{}
	case map[string]any:
		for key, item := range v {
			v[key] = preserveDocumentNulls(item)
		}
	case []any:
		for i, item := range v {
			v[i] = preserveDocumentNulls(item)
		}
	}
	return value
}

func (s *serviceRuntime) startDocumentRender(ctx context.Context, approval *templateprint.Conversion, source string, options templateprint.RenderOptions, names []string) (json.RawMessage, error) {
	id := uuid.NewString()
	renderCtx, cancel := context.WithCancel(ctx)
	render := &documentRender{
		owner: s, invocationDone: ctx.Done(), ctx: renderCtx, cancel: cancel, approval: approval, source: source,
		events: make(chan renderEvent), values: make(chan any),
	}
	options.Formatters = make(map[string]templateprint.Formatter, len(names))
	for _, name := range names {
		options.Formatters[name] = func(value any, args ...string) (any, error) {
			if args == nil {
				args = []string{}
			}
			call := &formatterCall{Name: name, Value: value, Args: args}
			if number, ok := value.(float64); ok && (math.IsNaN(number) || math.IsInf(number, 0)) {
				call.Value = nil
				call.Number = strconv.FormatFloat(number, 'g', -1, 64)
			}
			select {
			case render.events <- renderEvent{ID: id, Call: call}:
			case <-renderCtx.Done():
				return nil, renderCtx.Err()
			}
			select {
			case output := <-render.values:
				return output, nil
			case <-renderCtx.Done():
				return nil, renderCtx.Err()
			}
		}
	}
	documentRenders.Store(id, render)
	go func() {
		defer documentRenders.Delete(id)
		defer cancel()
		document, err := templateprint.RenderXML(source, options)
		select {
		case render.events <- renderEvent{XML: string(document), err: err}:
		case <-renderCtx.Done():
		}
	}()
	return render.reply()
}

func (r *documentRender) reply() (json.RawMessage, error) {
	select {
	case event := <-r.events:
		if event.err != nil {
			return nil, event.err
		}
		if r.approval != nil && event.Call == nil {
			r.approval.Record(r.source, []byte(event.XML))
		}
		return json.Marshal(event)
	case <-r.ctx.Done():
		return nil, r.ctx.Err()
	}
}

func (d *documentRequest) discard(ctx context.Context, invoke invokeScript) error {
	input, err := json.Marshal(map[string]any{"conversion": map[string]any{"id": d.conversion, "cancel": true}})
	if err != nil {
		return err
	}
	_, err = invoke(context.WithoutCancel(ctx), input)
	return err
}

// Run the external converter outside the VM's execution deadline and resume only its pending callback.
func (d *documentRequest) resume(ctx context.Context, invoke invokeScript) (json.RawMessage, error) {
	convertCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pdf, err := templateprint.ConvertPDF(convertCtx, d.rendered)
	d.rendered = nil
	return d.finish(ctx, invoke, pdf, err)
}

func (d *documentRequest) finish(ctx context.Context, invoke invokeScript, pdf []byte, err error) (json.RawMessage, error) {
	result := map[string]any{"id": d.conversion}
	switch {
	case ctx.Err() != nil:
		return nil, errors.Join(ctx.Err(), d.discard(ctx, invoke))
	case errors.Is(err, templateprint.ErrConverterUnavailable):
		result["error"] = "Cannot find LibreOffice"
	case err != nil:
		result["error"] = "Document conversion failed"
	default:
		d.pdf = pdf
	}
	input, err := json.Marshal(map[string]any{"conversion": result})
	if err != nil {
		return nil, err
	}
	output, err := invoke(ctx, input)
	if ctx.Err() != nil && !errors.Is(err, script.ErrPoisoned) && !errors.Is(err, script.ErrClosed) {
		return nil, errors.Join(ctx.Err(), d.discard(ctx, invoke))
	}
	return output, err
}
