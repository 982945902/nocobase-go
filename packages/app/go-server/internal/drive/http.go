package drive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"unicode/utf16"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
)

var (
	storageRead  = authorization.ActionAccess("fileStorage", "read")
	storageCheck = authorization.ActionAccess("fileStorage", "check")
)

// Mount registers the stock management API and snapshots stored Drive configuration at host startup.
// A plugin mounts its own authenticated or public content routes for the files it owns.
func (s *Service) Mount(mux *http.ServeMux, authz *authorization.Service, principal func(*http.Request) (authorization.Principal, error), permissions func(*http.Request) (*authorization.Permissions, error)) error {
	if err := s.Initialize(context.Background()); err != nil {
		return err
	}
	if err := authz.Register(storageRead, authorization.ActionOptions{CredentialAllowed: true}); err != nil {
		return err
	}
	alias := authorization.Check{Resource: authorization.Resource{Type: "settings", ID: "file-storage"}, Action: "check"}
	if err := authz.Register(storageCheck, authorization.ActionOptions{CredentialAllowed: true, Aliases: []authorization.Check{alias}}); err != nil {
		return err
	}
	guard := func(check authorization.Check, reason, message string, handle func(http.ResponseWriter, *http.Request, *authorization.Permissions) error) http.HandlerFunc {
		return apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			w.Header().Set("Cache-Control", "private, no-store")
			var p *authorization.Permissions
			if permissions != nil {
				var err error
				p, err = permissions(r)
				if err != nil {
					return err
				}
			}
			if p == nil {
				identity, err := principal(r)
				if err != nil {
					return err
				}
				if identity.ID == "" {
					return apierror.NewHTTP(http.StatusUnauthorized, "Authentication is required.")
				}
				p, err = authz.Resolve(r.Context(), identity)
				if err != nil {
					return err
				}
			}
			if !p.Can(r.Context(), check) {
				return fileError(apierror.PermissionDenied, reason, message, 0, nil)
			}
			return handle(w, r, p)
		})
	}
	mux.HandleFunc("GET /api/file/storage", guard(storageRead, "FILE_STORAGE_ACCESS_REQUIRED", "File storage access is required.", func(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
		return writeData(w, s.storage(r.Context(), p.Can(r.Context(), storageCheck)))
	}))
	mux.HandleFunc("POST /api/file/disks/{disk}/check", guard(storageCheck, "FILE_STORAGE_CHECK_REQUIRED", "Permission to check file storage is required.", func(w http.ResponseWriter, r *http.Request, _ *authorization.Permissions) error {
		name := r.PathValue("disk")
		if name == "" || utf16Length(name) > 255 {
			return apierror.InvalidInput([]apierror.InputIssue{{Path: []any{"disk"}, Code: "too_big", Message: "Too big: expected string to have <=255 characters"}})
		}
		result, err := s.Check(r.Context(), name)
		if errors.Is(err, ErrDiskNotFound) {
			return fileError(apierror.NotFoundStatus, "DISK_NOT_FOUND", fmt.Sprintf("Disk \"%s\" is not configured.", name), 0, nil)
		}
		if err != nil {
			return err
		}
		return writeData(w, result)
	}))
	return nil
}

func utf16Length(value string) int {
	length := 0
	for _, ch := range value {
		if utf16.RuneLen(ch) == 2 {
			length++
		}
		length++
	}
	return length
}

func writeData(w http.ResponseWriter, value any) error {
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	return json.NewEncoder(w).Encode(struct {
		Data any `json:"data"`
	}{value})
}

func fileError(status apierror.Status, reason, message string, code int, cause error) *apierror.Error {
	return apierror.New(apierror.Options{Status: status, Domain: "file", Reason: reason, Message: message, HTTPStatus: code, Cause: cause})
}
