package runners

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"nocobase.local/server/internal/agents/distribution"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/database"
)

func runnerSubject(p object) map[string]string {
	return map[string]string{"kind": "runner", "id": text(p["id"]), "label": text(p["name"])}
}

func upgradeNotice(h *host.Host, p object, protocol int) host.Event {
	id, name := text(p["id"]), text(p["name"])
	required := compatibility(protocol)
	upgrades := distribution.Upgrade(h, text(p["product"]), text(p["os"])+"-"+text(p["arch"]), text(p["version"]), cleanFeatures(p["features"]))
	latest := mapping(upgrades["upgrade"])["latestVersion"]
	if latest == nil {
		latest = mapping(upgrades["npmUpgrade"])["latestVersion"]
	}
	return host.Event{Type: "notice", Notice: &host.Notice{Type: "runner_upgrade_required", Key: "runners:runner-upgrade-required:" + id + ":" + strconv.Itoa(protocol), UserIDs: []string{text(p["ownerUserId"])}, Subject: runnerSubject(p), Title: name + " needs an upgrade", Body: text(required["message"]) + " It runs nothing until then.", Params: object{"runnerName": name, "runnerVersion": p["version"], "protocolVersion": protocol, "minProtocolVersion": required["minProtocolVersion"], "maxProtocolVersion": required["protocolVersion"], "latestVersion": latest}}}
}

func revokeNotice(ctx context.Context, tx *sql.Tx, p object, by string) (host.Event, error) {
	var name sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT name FROM "user" WHERE id=? AND deleted_at IS NULL`, by).Scan(&name)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return host.Event{}, err
	}
	label := name.String
	if !name.Valid {
		label = "A manager of runners"
	}
	runner := text(p["name"])
	return host.Event{Type: "notice", Notice: &host.Notice{Type: "runner_revoked", Key: "runners:runner-revoked:" + text(p["id"]), UserIDs: []string{text(p["ownerUserId"])}, Subject: runnerSubject(p), Title: runner + " was revoked", Body: label + " revoked your runner " + runner + ". It takes no more work; register it again to use it.", Params: object{"runnerName": runner, "revokedByUserId": by, "revokedByName": nullable(name)}}}, nil
}

func changeProtocol(ctx context.Context, h *host.Host, next runnerIdentity, credentialID string, at database.UTCDateTime) error {
	tx, err := h.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Only the writer that changes the stored state publishes the transition.
	query := `SELECT status,protocol_version FROM ag_runners WHERE id=?`
	if database.IsPostgres(h.DB) {
		query += " FOR UPDATE"
	}
	var oldStatus string
	var oldVersion int
	err = tx.QueryRowContext(ctx, query, next.id).Scan(&oldStatus, &oldVersion)
	if errors.Is(err, sql.ErrNoRows) || oldStatus == "revoked" {
		return revoked()
	}
	if err != nil {
		return err
	}
	if oldStatus == next.status && oldVersion == next.protocol {
		return nil
	}
	if _, err = tx.ExecContext(ctx, `UPDATE ag_runners SET last_seen_at=?,status=?,protocol_version=? WHERE id=? AND status<>'revoked'`, at, next.status, next.protocol, next.id); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE ag_runner_credentials SET last_used_at=? WHERE id=? AND revoked_at IS NULL`, at, credentialID); err != nil {
		return err
	}
	ask := next.status == "upgrade_required" && oldStatus != next.status && h.Events.Listening("notice")
	clear := next.status == "online" && !SupportsProtocol(oldVersion) && h.Events.Listening("notice.cleared")
	var v runner
	if ask || clear {
		v, err = getRunner(ctx, tx, next.id)
		if err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	NotifyChanged(ctx, h, next.id)
	if ask && text(v.public["ownerUserId"]) != "" {
		h.Events.Emit(upgradeNotice(h, v.public, next.protocol))
	}
	if clear {
		h.Events.Emit(host.Event{Type: "notice.cleared", Notice: &host.Notice{Type: "runner_upgrade_required", Subject: runnerSubject(v.public)}})
	}
	return nil
}
