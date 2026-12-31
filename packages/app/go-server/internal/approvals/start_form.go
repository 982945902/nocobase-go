package approvals

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"

	"nocobase.local/server/internal/authorization"
)

type StartForm struct {
	key, actor, version string
	page                object
}

func (d *Directory) StartForm(ctx context.Context, key string, p *authorization.Permissions, query url.Values, zone string, result *StartForm) (object, error) {
	if d.service == nil || !keyPattern.MatchString(key) {
		return nil, errors.New("invalid approval start request")
	}
	s := d.service
	actor := p.Principal().ID
	tx, err := s.host.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var skipEnabled, skipInitiator bool
	if draft := query.Get("draftId"); draft != "" {
		if !validID(draft) {
			return nil, errors.New("invalid approval draft")
		}
		var raw sql.NullString
		err = tx.QueryRowContext(ctx, `SELECT CAST(ext AS text) FROM approval_flow_documents WHERE id=? AND approval_key=? AND applicant_id=? AND status='draft'`, draft, key, actor).Scan(&raw)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if raw.Valid {
			var ext object
			if err := decodeStoredJSON(raw.String, &ext); err != nil {
				return nil, err
			}
			plugin := asObject(ext["pluginStart"])
			skipEnabled = asBool(plugin["skipEnabled"])
			skipInitiator = asBool(plugin["skipInitiator"])
		}
	}
	var current int64
	var enabled bool
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(f.current_version_id,0),COALESCE(s.enabled,false) FROM approval_flows f LEFT JOIN approval_flow_settings s ON s.key=f.key WHERE f.key=?`, key).Scan(&current, &enabled)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if (!enabled && !skipEnabled) || current == 0 {
		return object{"disabled": true, "plugin": skipEnabled}, nil
	}
	def, err := findVersion(ctx, tx, "key=? AND id=?", key, current)
	if err != nil {
		return nil, err
	}
	if def.State != "ready" {
		return object{"disabled": true, "plugin": skipEnabled}, nil
	}
	var actorName string
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(name,''),NULLIF(username,''),id) FROM "user" WHERE id=? AND kind='person' AND disabled_at IS NULL AND deleted_at IS NULL`, actor).Scan(&actorName)
	if errors.Is(err, sql.ErrNoRows) {
		return object{"denied": true}, nil
	}
	if err != nil {
		return nil, err
	}
	model, err := def.model()
	if err != nil {
		return nil, err
	}
	if !skipInitiator && !asBool(model.Start["allUsers"]) {
		var audience flowAudience
		if err := audience.resolve(def.Files["flow.json"], jsonText(def.Env["start"])); err != nil {
			return nil, err
		}
		var held []string
		if len(audience.roles) != 0 {
			held, err = stringRows(ctx, tx, `SELECT permission_set_key FROM authorization_permission_set_assignments WHERE subject_id=? AND subject_type='user'`, actor)
			if err != nil {
				return nil, err
			}
		}
		if !audience.includes(actor, held) {
			return object{"denied": true}, nil
		}
	}
	var receipt object
	if request := strings.TrimSpace(query.Get("requestId")); request != "" {
		var raw string
		operation := "start:" + key + ":" + actor
		err := tx.QueryRowContext(ctx, `SELECT CAST(response AS text) FROM approval_flow_requests WHERE run_id=0 AND request_id=? AND operation=?`, request, operation).Scan(&raw)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			var stored object
			if err := decodeStoredJSON(raw, &stored); err != nil {
				return nil, err
			}
			receipt = object{"requestId": request, "operation": operation, "response": object{"documentId": stored["documentId"]}}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	access := model.access(nil, "start")
	fields := make([]object, 0, len(access))
	for _, f := range model.Fields {
		if _, ok := access[asString(f["name"])]; ok {
			fields = append(fields, f)
		}
	}
	info := object{}
	for _, name := range []string{"name", "category", "icon", "description", "startFormOrder"} {
		if value, ok := model.Approval[name]; ok {
			info[name] = value
		}
	}
	texts := map[string]map[string]string{}
	for path := range def.Files {
		if strings.HasPrefix(path, "locales/") && strings.HasSuffix(path, ".json") {
			locale := strings.TrimSuffix(strings.TrimPrefix(path, "locales/"), ".json")
			texts[locale] = model.texts(locale)
		}
	}
	result.key, result.actor, result.version = key, actor, id(def.ID)
	if def.Files["steps/start.tsx"] != "" {
		result.page = object{}
		s.attachPage(ctx, result.page, def, model, "start", "start/"+key, query.Get("locale"))
	}
	at := now()
	local := at
	if zone != "" && zone != "UTC" && zone != "Local" {
		if loc, err := time.LoadLocation(zone); err == nil {
			local = at.In(loc)
		}
	}
	return object{"key": key, "versionId": result.version, "versionNo": def.No, "revision": def.Revision, "approval": info, "texts": texts, "draft": model.Start["draft"] != false, "fields": fields, "access": access, "actor": object{"id": actor, "nickname": actorName}, "receipt": receipt, "now": at.UnixMilli(), "wall": local.Format("2006-01-02T15:04:05.000Z")}, nil
}

func (f *StartForm) Complete(body *string) error {
	if body == nil || f.version == "" {
		return errors.New("missing approval form")
	}
	if f.page == nil {
		return nil
	}
	var envelope struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(*body), &envelope); err != nil {
		return err
	}
	data := envelope.Data
	if string(data["key"]) != jsonText(f.key) || string(data["viewerId"]) != jsonText(f.actor) || string(data["versionId"]) != jsonText(f.version) || string(data["ui"]) != "null" {
		return errors.New("approval form mismatch")
	}
	for k, v := range f.page {
		data[k] = json.RawMessage(jsonText(v))
	}
	*body = jsonText(envelope)
	f.page = nil
	return nil
}
