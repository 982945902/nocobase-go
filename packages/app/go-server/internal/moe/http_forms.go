package moe

import (
	"bytes"
	_ "embed"
	"io"
	"mime"
	"mime/multipart"
	"sync"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
)

//go:embed http_forms.js
var httpFormsSource string

var compileHTTPForms = sync.OnceValues(func() (*moejs.Script, error) {
	return moejs.CompileScript("http_forms.js", httpFormsSource)
})

func installHTTPForms(rt *moejs.Runtime) error {
	program, err := compileHTTPForms()
	if err != nil {
		return err
	}
	bootstrap, err := rt.RunScript(program)
	if err != nil {
		return err
	}
	_, err = rt.CallFunction(bootstrap, engine.Undefined(),
		rt.Function("parseForm", 3, parseForm),
		rt.Function("multipartBoundary", 0, func(_ *engine.Realm, _ engine.Value, _ []engine.Value) (engine.Value, error) {
			return engine.StringValue(engine.FromGoString(multipart.NewWriter(io.Discard).Boundary())), nil
		}),
	)
	return err
}

func parseForm(r *engine.Realm, _ engine.Value, args []engine.Value) (engine.Value, error) {
	data, _ := args[0].AsObject().BufferData()
	mediaType, params, err := mime.ParseMediaType(args[1].AsString().GoString())
	if err != nil {
		return engine.Undefined(), r.TypeError("Invalid form Content-Type")
	}
	appendPart := args[2].AsObject()
	switch mediaType {
	case "application/x-www-form-urlencoded":
		err = readURLForm(r, data, appendPart)
	case "multipart/form-data":
		err = readMultipart(r, data, params["boundary"], appendPart)
	default:
		err = r.TypeError("Unsupported form Content-Type")
	}
	return engine.Undefined(), err
}

func readURLForm(r *engine.Realm, data []byte, appendPart *engine.Object) error {
	for field := range bytes.SplitSeq(data, []byte{'&'}) {
		if err := r.CheckInterrupt(); err != nil {
			return err
		}
		if len(field) == 0 {
			continue
		}
		name, value, _ := bytes.Cut(field, []byte{'='})
		key, err := decodeURLField(r, name)
		if err != nil {
			return err
		}
		text, err := decodeURLField(r, value)
		if err != nil {
			return err
		}
		if _, err := r.CallObject(appendPart, engine.Undefined(), []engine.Value{
			engine.ObjectValue(key), engine.Null(), engine.Undefined(), engine.ObjectValue(text),
		}); err != nil {
			return err
		}
	}
	return nil
}

// Percent escapes are decoded before UTF-8. Invalid escapes stay literal.
func decodeURLField(r *engine.Realm, field []byte) (*engine.Object, error) {
	if err := r.ChargeMemory(len(field)); err != nil {
		return nil, err
	}
	decoded := make([]byte, 0, len(field))
	for i := 0; i < len(field); i++ {
		c := field[i]
		if c == '+' {
			c = ' '
		} else if c == '%' && i+2 < len(field) {
			hi, lo := hexDigit(field[i+1]), hexDigit(field[i+2])
			if hi < 16 && lo < 16 {
				c = hi<<4 | lo
				i += 2
			}
		}
		decoded = append(decoded, c)
	}
	return r.NewUint8Array(decoded, nil)
}

func hexDigit(c byte) byte {
	if c >= '0' && c <= '9' {
		return c - '0'
	}
	c |= 0x20
	if c >= 'a' && c <= 'f' {
		return c - 'a' + 10
	}
	return 16
}

func readMultipart(r *engine.Realm, data []byte, boundary string, appendPart *engine.Object) error {
	// SetBoundary checks the MIME boundary syntax without writing any data.
	var validator multipart.Writer
	if err := validator.SetBoundary(boundary); err != nil {
		return r.TypeError("Invalid multipart boundary")
	}
	reader := multipart.NewReader(bytes.NewReader(data), boundary)
	var chunk [16 << 10]byte
	for {
		if err := r.CheckInterrupt(); err != nil {
			return err
		}
		part, err := reader.NextRawPart()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return r.TypeError("Invalid multipart form: %v", err)
		}
		disposition, params, err := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		name, hasName := params["name"]
		if err != nil || disposition != "form-data" || !hasName {
			return r.TypeError("Invalid multipart Content-Disposition")
		}
		fileName, isFile := params["filename"]
		contentType := part.Header.Get("Content-Type")
		if isFile && contentType == "" {
			contentType = "text/plain"
		}
		if err := r.ChargeMemory(2 * (len(name) + len(fileName) + len(contentType))); err != nil {
			return err
		}
		body, err := readFormPart(r, part, chunk[:], len(data))
		if err != nil {
			return err
		}
		view, err := r.NewUint8Array(body, nil)
		if err != nil {
			return err
		}
		filename := engine.Null()
		if isFile {
			filename = engine.StringValue(engine.FromGoString(fileName))
		}
		if _, err := r.CallObject(appendPart, engine.Undefined(), []engine.Value{
			engine.StringValue(engine.FromGoString(name)), filename,
			engine.StringValue(engine.FromGoString(contentType)), engine.ObjectValue(view),
		}); err != nil {
			return err
		}
	}
}

func readFormPart(r *engine.Realm, part *multipart.Part, chunk []byte, totalSize int) ([]byte, error) {
	var data []byte
	for {
		n, err := part.Read(chunk)
		if needed := len(data) + n; needed > cap(data) {
			capacity := min(max(needed, 2*cap(data)), totalSize)
			if err := r.ChargeMemory(capacity); err != nil {
				return nil, err
			}
			grown := make([]byte, len(data), capacity)
			copy(grown, data)
			data = grown
		}
		data = append(data, chunk[:n]...)
		if err == io.EOF {
			// The realm measures an adopted ArrayBuffer by its byte length.
			if cap(data) != len(data) {
				if err := r.ChargeMemory(len(data)); err != nil {
					return nil, err
				}
				data = bytes.Clone(data)
			}
			return data, nil
		}
		if err != nil {
			return nil, r.TypeError("Invalid multipart form: %v", err)
		}
	}
}
