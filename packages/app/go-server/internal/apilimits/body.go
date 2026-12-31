package apilimits

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"nocobase.local/server/internal/apierror"
	"os"
)

func bodyLimit(next http.Handler, max int64) http.Handler {
	reject := apierror.New(apierror.Options{Status: apierror.InvalidArgument, HTTPStatus: 413, Domain: apierror.AppDomain, Reason: "BODY_TOO_LARGE", Message: fmt.Sprintf("The request body exceeds the application's limit of %d bytes.", max)})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > max {
			apierror.Write(w, r, reject)
			return
		}
		if r.ContentLength < 0 && r.Body != nil {
			limited := io.LimitReader(r.Body, max+1)
			const memory = 1 << 20
			data, err := io.ReadAll(io.LimitReader(limited, memory+1))
			if err != nil {
				apierror.Write(w, r, err)
				return
			}
			if int64(len(data)) > max {
				apierror.Write(w, r, reject)
				return
			}
			var body io.Reader = bytes.NewReader(data)
			if len(data) > memory {
				file, err := os.CreateTemp("", "nocobase-body-*")
				if err != nil {
					apierror.Write(w, r, err)
					return
				}
				defer os.Remove(file.Name())
				defer file.Close()
				n, err := io.Copy(file, io.MultiReader(body, limited))
				if err != nil {
					apierror.Write(w, r, err)
					return
				}
				if n > max {
					apierror.Write(w, r, reject)
					return
				}
				body = io.NewSectionReader(file, 0, n)
			}
			r = r.WithContext(r.Context())
			r.Body = io.NopCloser(body)
		}
		next.ServeHTTP(w, r)
	})
}
