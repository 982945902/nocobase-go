package knowledge

import (
	"context"
	"errors"
	"io"
	"os"
	"strconv"
)

var downloadFields = projection("kb_doc_versions", []string{"fileId", "parseStatus", "parseError"})

func (v *Invocation) TakeDownload(ctx context.Context, reference []byte, length string) (io.ReadCloser, error) {
	row := v.download
	if !v.downloading || row == nil || string(reference) != str(row["id"]) || length != strconv.Itoa(integer(row["size"])) {
		return nil, errReadScope
	}
	v.download = nil
	f, err := v.r.openFile(ctx, row)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fileMissing()
	}
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() != int64(integer(row["size"])) {
		f.Close()
		return nil, errReadScope
	}
	return f, nil
}
