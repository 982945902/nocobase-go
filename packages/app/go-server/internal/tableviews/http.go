package tableviews

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/submission"
)

const settingsPath = "/api/tableViewSettings"
const defaultsPath = "/api/tableViewDefaults"
const bodyLimit = 64 * 1024

type handler struct {
	host    *host.Host
	sources *Registry
	store   store
}

// Register mounts the plugin routes with an empty table-source registry.
func Register(mux *http.ServeMux, h *host.Host) error {
	return RegisterWithSources(mux, h, &Registry{})
}

// RegisterWithSources mounts the routes for sources registered by the application.
func RegisterWithSources(mux *http.ServeMux, h *host.Host, sources *Registry) error {
	if mux == nil || h == nil || h.DB == nil || sources == nil || h.Permissions == nil && (h.Principal == nil || h.Authz == nil) {
		return fmt.Errorf("table views require a router, database, authorization and source registry")
	}
	s := &handler{host: h, sources: sources, store: store{postgres: database.IsPostgres(h.DB), mysql: database.IsMySQL(h.DB), oracle: database.IsOracle(h.DB)}}
	mux.HandleFunc("GET "+settingsPath, apierror.HandlerFunc(s.settings))
	for _, scope := range []string{personalScope, defaultScope} {
		path := settingsPath
		if scope == defaultScope {
			path = defaultsPath
		}
		for _, method := range []string{http.MethodPut, http.MethodDelete} {
			mux.HandleFunc(method+" "+path, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
				return s.mutate(w, r, scope, path, method == http.MethodPut)
			}))
		}
	}
	return nil
}

func (h *handler) reader(r *http.Request) (Reader, error) {
	resolve := h.host.Permissions
	if resolve == nil {
		resolve = h.host.Person
	}
	p, err := resolve(r)
	if err != nil {
		return Reader{}, err
	}
	return Reader{UserID: p.Principal().ID, Permissions: p}, nil
}

func (h *handler) open(r *http.Request, reader Reader, key string) (*registeredSource, error) {
	source := h.sources.get(key)
	if source == nil {
		return nil, viewError(apierror.NotFoundStatus, "TABLE_NOT_FOUND", "This table has no table settings.")
	}
	if err := source.access.CanRead(r.Context(), reader); err != nil {
		return nil, err
	}
	return source, nil
}

func (h *handler) settings(w http.ResponseWriter, r *http.Request) error {
	reader, err := h.reader(r)
	if err != nil {
		return err
	}
	key, err := readTable(r)
	if err != nil {
		return err
	}
	source, err := h.open(r, reader, key)
	if err != nil {
		return err
	}
	ctx := r.Context()
	settings, err := h.store.settings(ctx, h.host.DB, source.source, reader.UserID)
	if err != nil {
		return err
	}
	if settings.CanCustomize, err = source.access.CanCustomize(ctx, reader); err != nil {
		return err
	}
	if settings.CanPublish, err = source.access.CanPublish(ctx, reader); err != nil {
		return err
	}
	return respond(w, settings)
}

type saveInput struct {
	Table  string          `json:"table"`
	Config TableViewConfig `json:"config"`
}

func (h *handler) mutate(w http.ResponseWriter, r *http.Request, scope, path string, save bool) error {
	reader, err := h.reader(r)
	if err != nil {
		return err
	}
	var body []byte
	if save {
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, bodyLimit))
		if err != nil {
			var limit *http.MaxBytesError
			if errors.As(err, &limit) {
				return apierror.New(apierror.Options{Status: apierror.InvalidArgument, Reason: "BODY_TOO_LARGE", Domain: apierror.AppDomain, HTTPStatus: http.StatusRequestEntityTooLarge, Message: "The request body exceeds the application's limit of 65536 bytes."})
			}
			return err
		}
	}
	keyValues := r.Header.Values("Idempotency-Key")
	if len(keyValues) == 0 {
		return invalidInput("idempotency-key", "invalid_type", "Expected a string.")
	}
	key := strings.Join(keyValues, ", ")
	var input saveInput
	if save {
		input, err = readSaveInput(r, body)
	} else {
		input.Table, err = readTable(r)
	}
	if err != nil {
		return err
	}
	ctx := r.Context()
	authorize := func(reader Reader) error {
		source, err := h.open(r, reader, input.Table)
		if err != nil {
			return err
		}
		check := source.access.CanCustomize
		if scope == defaultScope {
			check = source.access.CanPublish
		}
		permitted, err := check(ctx, reader)
		if err != nil {
			return err
		}
		if !permitted {
			if scope == defaultScope {
				return viewError(apierror.PermissionDenied, "TABLE_VIEW_PUBLISH_DENIED", "Changing everyone's default of this table requires the publish permission.")
			}
			return viewError(apierror.PermissionDenied, "TABLE_VIEW_CUSTOMIZE_DENIED", "Changing your own settings of this table requires the customize permission.")
		}
		if save {
			if problem := CheckViewQuery(source.source, input.Config.Filters, input.Config.Sort); problem != nil {
				return problem.apiError()
			}
		}
		return nil
	}
	if err := authorize(reader); err != nil {
		return err
	}
	if key == "" {
		return apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Reason: "INVALID_OPERATION_KEY", Domain: apierror.AppDomain, Message: "An operation key must contain a millisecond timestamp and UUID."})
	}
	var fingerprint any = input
	verb := "save"
	if !save {
		fingerprint = map[string]string{"table": input.Table}
		verb = "reset"
	}
	owner := reader.UserID
	if scope == defaultScope {
		owner = Everyone
	}
	data, replayed, err := submission.Execute(ctx, h.host.DB, key, h.host.Config.App.Name+":"+reader.UserID, strings.TrimPrefix(path, "/api/")+"/"+input.Table+"/"+verb, fingerprint,
		func(*TableView) error {
			current, err := h.reader(r)
			if err != nil {
				return err
			}
			if current.UserID != reader.UserID {
				return viewError(apierror.PermissionDenied, "AUTHORIZATION_DENIED", "Authorization denied")
			}
			return authorize(current)
		},
		func(tx *sql.Tx) (*TableView, error) {
			if save {
				return h.store.save(ctx, tx, input.Table, scope, owner, input.Config)
			}
			return h.store.reset(ctx, tx, input.Table, scope, owner)
		},
	)
	if err != nil {
		var fault *apierror.Error
		if errors.As(err, &fault) {
			payload := fault.Payload("")
			if payload.Domain == "" && (strings.HasPrefix(payload.Reason, "OPERATION_") || payload.Reason == "INVALID_OPERATION_KEY") {
				return apierror.New(apierror.Options{Status: payload.Status, Reason: payload.Reason, Domain: apierror.AppDomain, Message: payload.Message})
			}
		}
		return err
	}
	w.Header().Set("Idempotency-Replayed", strconv.FormatBool(replayed))
	return respond(w, data)
}

func readTable(r *http.Request) (string, error) {
	values := r.URL.Query()["table"]
	if len(values) != 1 {
		return "", invalidInput("table", "invalid_type", "Expected a string.")
	}
	return parseString(values[0], "table", 1, 128)
}

func readSaveInput(r *http.Request, body []byte) (saveInput, error) {
	var input saveInput
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	var raw any
	if mediaType == "application/json" || strings.HasPrefix(mediaType, "application/") && strings.HasSuffix(mediaType, "+json") {
		if err := json.Unmarshal(body, &raw); err != nil {
			return input, invalidInput("", "invalid_type", "Malformed JSON in request body.")
		}
	}
	obj, err := object(raw, "", "table", "config")
	if err != nil {
		return input, err
	}
	input.Table, err = parseString(obj["table"], "table", 1, 128)
	if err != nil {
		return input, err
	}
	input.Config, err = parseConfig(obj["config"])
	return input, err
}

func viewError(status apierror.Status, reason, message string) error {
	return apierror.New(apierror.Options{Status: status, Reason: reason, Domain: "tableViews", Message: message})
}

func respond(w http.ResponseWriter, data any) error {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	return json.NewEncoder(w).Encode(struct {
		Data any `json:"data"`
	}{data})
}
