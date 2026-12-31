package mail

import (
	"context"
	"encoding/json"
	"strings"
	"unicode/utf16"

	"nocobase.local/server/internal/mailtransport"
)

type connectionAttempt struct {
	input                                               accountInput
	authorized                                          mailtransport.ConnectedAccount
	subject, marker, handle, oldHandle, previous        string
	checked, pending, matched, locked, saved, committed bool
}

func (c *connectionAttempt) protect(body []byte) []byte {
	var data obj
	if json.Unmarshal(body, &data) != nil {
		return []byte("!")
	}
	if data == nil {
		return []byte("null")
	}
	if value, ok := data["password"]; ok {
		password, ok := value.(string)
		if !ok || strings.TrimSpace(password) == "" || len(utf16.Encode([]rune(password))) > 4000 {
			data["password"] = ""
		} else {
			c.marker = newID()
			data["password"] = c.marker
			c.input.Password = password
		}
	}
	c.input.Type = text(data["type"])
	c.input.Name = text(data["name"])
	c.input.Address = text(data["address"])
	c.input.DisplayName = text(data["displayName"])
	if value, ok := data["username"]; ok {
		username, valid := value.(string)
		if !valid || len(utf16.Encode([]rune(username))) > 4000 {
			data["username"] = nil
		} else {
			c.input.Username = username
			c.subject = newID()
			data["username"] = c.subject
		}
	}
	maskInvalidMailSecrets(data, "password")
	if c.subject == "" {
		c.subject = strings.TrimSpace(c.input.Address)
	}
	dataBytes, _ := json.Marshal(data)
	return dataBytes
}

func (m *Metadata) connectCall(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	c, s := m.connection, m.job.service
	in := &c.input
	switch method {
	case "connectConfig":
		var identity struct{ Type, Name string }
		if json.Unmarshal(raw, &identity) != nil || identity.Type != in.Type || identity.Name != in.Name || m.tx != nil {
			return nil, errMetadataScope
		}
		if _, err := s.provider(ctx, in.Type, in.Name); err != nil {
			return false, nil
		}
		return true, nil
	case "provider":
		var command struct{ Type, Name, Address, DisplayName, Password string }
		if c.pending || c.marker == "" || c.handle != "" || json.Unmarshal(raw, &command) != nil || command.Type != in.Type || command.Name != in.Name || command.Address != in.Address || command.DisplayName != in.DisplayName || command.Password != c.marker {
			return nil, errMetadataScope
		}
		c.pending = true
		return nil, nil
	case "releaseCredential":
		var command struct{ Handle string }
		if json.Unmarshal(raw, &command) != nil || command.Handle == "" {
			return nil, errMetadataScope
		}
		switch {
		case !c.committed && command.Handle == c.handle:
			c.authorized = mailtransport.ConnectedAccount{}
			c.handle = ""
		case c.committed && command.Handle == c.oldHandle:
			c.oldHandle = ""
		default:
			return nil, errMetadataScope
		}
		return true, nil
	case "connectInterval":
		return s.runtimeInterval(ctx)
	}
	if c.handle == "" {
		return nil, errMetadataScope
	}
	if c.committed && !c.matched && (!m.job.finished || method == "commit" || method == "kick" || method == "rollback") {
		return m.jobCall(ctx, method, raw)
	}
	switch method {
	case "query":
		var q metadataQuery
		if json.Unmarshal(raw, &q) != nil || q.Transaction != (m.tx != nil) {
			return nil, errMetadataScope
		}
		if q.Table == metaAccounts {
			return m.connectAccountQuery(ctx, q)
		}
		if (q.Table != metaIdentities && q.Table != metaSignatures) || m.accountID == "" {
			return nil, errMetadataScope
		}
		if m.tx == nil && q.Operation == "select" && c.matched {
			return m.execute(ctx, m.db, metadataTables[q.Table], q)
		}
		if m.tx == nil || !c.saved {
			return nil, errMetadataScope
		}
		if q.Table == metaIdentities && q.Operation != "select" && q.Operation != "delete" {
			if _, ok := q.Data["primaryForAccountId"]; !ok || len(q.Data) != 1 || q.Data["primaryForAccountId"] != nil {
				if q.Data["accountId"] != m.accountID || (q.Operation == "update" && !q.matchesID(q.Data["id"])) || q.Data["primaryForAccountId"] != nil && q.Data["primaryForAccountId"] != m.accountID {
					return nil, errMetadataScope
				}
			}
		}
		if q.Operation != "select" && q.Operation != "insert" && q.Operation != "delete" && q.Operation != "update" {
			return nil, errMetadataScope
		}
		return m.execute(ctx, m.tx, metadataTables[q.Table], q)
	case "begin":
		if !c.checked || c.saved {
			return nil, errMetadataScope
		}
		if _, err := m.transaction(ctx, method); err != nil {
			return nil, err
		}
		if err := s.lockProviderConfig(ctx, m.tx, in.Type, in.Name); err != nil {
			m.Close()
			return nil, err
		}
		return obj{}, nil
	case "commit":
		if m.tx == nil || !c.saved || c.committed {
			return nil, errMetadataScope
		}
		var valid bool
		if err := m.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mail_identities WHERE account_id=? AND primary_for_account_id=?)`, m.accountID, m.accountID).Scan(&valid); err != nil || !valid {
			return nil, errMetadataScope
		}
		if c.previous != "" {
			if _, err := m.tx.ExecContext(ctx, `DELETE FROM mail_credentials WHERE reference=? AND purpose='account' AND NOT EXISTS (SELECT 1 FROM mail_accounts WHERE credential_reference=?)`, c.previous, c.previous); err != nil {
				return nil, err
			}
		}
		result, err := m.transaction(ctx, method)
		if err == nil {
			c.committed = true
		}
		return result, err
	case "rollback":
		return m.transaction(ctx, method)
	}
	return nil, errMetadataScope
}

func (m *Metadata) connectProvider(ctx context.Context) (any, error) {
	c, s := m.connection, m.job.service
	if !c.pending {
		return nil, errMetadataScope
	}
	c.pending = false
	in := &c.input
	entry, err := s.provider(ctx, in.Type, in.Name)
	if err != nil {
		return nil, err
	}
	var out mailtransport.ConnectedAccount
	if p, ok := s.registeredProvider(in.Type); ok {
		out, err = p.Connect(ctx, in.Address, in.DisplayName, in.Name)
	} else if in.Type == "imap-smtp" {
		client, e := s.transport(entry)
		if e != nil {
			return nil, e
		}
		out.Address = strings.ToLower(strings.TrimSpace(in.Address))
		out.DisplayName = strings.TrimSpace(in.DisplayName)
		out.Credential = mailtransport.Credential{Username: firstNonblank(strings.TrimSpace(in.Username), strings.TrimSpace(in.Address)), Password: in.Password}
		out.AuthorizationSubject = out.Credential.Username
		err = client.Connect(ctx, out.Credential)
	} else {
		return nil, errMetadataScope
	}
	in.Password = ""
	c.marker = ""
	if err != nil {
		return obj{"ok": false, "error": publicFailure(err)}, nil
	}
	return c.projectAuthorized(out)
}

func (c *connectionAttempt) projectAuthorized(out mailtransport.ConnectedAccount) (any, error) {
	if out.Credential.Scopes == nil {
		out.Credential.Scopes = []string{}
	}
	c.authorized = out
	c.handle = newID()
	value := obj{"address": out.Address, "credentialReference": c.handle, "scopes": out.Credential.Scopes}
	if out.DisplayName != "" {
		value["displayName"] = out.DisplayName
	}
	if out.Identities != nil {
		value["identities"] = out.Identities
	}
	if c.input.Type != "imap-smtp" {
		c.subject = out.AuthorizationSubject
	}
	if out.AuthorizationSubject != "" {
		value["authorizationSubject"] = c.subject
	}
	return obj{"ok": true, "value": value}, nil
}

func (m *Metadata) findConnection(ctx context.Context, q metadataQuery) (any, error) {
	c := m.connection
	if c.checked || len(q.Conditions) != 3 || q.Limit == nil || *q.Limit != 1 || q.Conditions[0] != (metadataCondition{"providerType", "=", c.input.Type}) || q.Conditions[1] != (metadataCondition{"providerName", "=", c.input.Name}) {
		return nil, errMetadataScope
	}
	field := q.Conditions[2]
	cond := "address=?"
	switch field.Column {
	case "authorizationSubject":
		if c.authorized.AuthorizationSubject == "" || field.Value != c.subject {
			return nil, errMetadataScope
		}
		field.Value = c.authorized.AuthorizationSubject
		cond = "authorization_subject=?"
	case "address":
		if field.Value != strings.ToLower(strings.TrimSpace(c.authorized.Address)) {
			return nil, errMetadataScope
		}
	default:
		return nil, errMetadataScope
	}
	if field.Operator != "=" {
		return nil, errMetadataScope
	}
	row, err := readOne(ctx, m.db, "SELECT id::text,user_id,credential_reference FROM mail_accounts WHERE provider_type=? AND provider_name=? AND "+cond, c.input.Type, c.input.Name, field.Value)
	if err != nil {
		return nil, err
	}
	if row == nil {
		c.checked = field.Column == "address"
		return obj{"rows": []obj{}}, nil
	}
	if row["user_id"] != m.actor {
		return nil, errMetadataScope
	}
	m.accountID = text(row["id"])
	c.checked = true
	c.matched = true
	c.previous = text(row["credential_reference"])
	c.oldHandle = newID()
	result, err := m.execute(ctx, m.db, metadataTables[metaAccounts], metadataQuery{Table: metaAccounts, Operation: "select"})
	if err != nil {
		return nil, err
	}
	rows := result.(obj)["rows"].([]obj)
	if len(rows) != 1 {
		return nil, errMetadataScope
	}
	rows[0]["credentialReference"] = c.oldHandle
	return result, nil
}

func (m *Metadata) connectAccountQuery(ctx context.Context, q metadataQuery) (any, error) {
	c := m.connection
	if m.tx == nil && q.Operation == "select" {
		return m.findConnection(ctx, q)
	}
	if m.tx == nil || c.saved {
		return nil, errMetadataScope
	}
	if q.Operation == "select" {
		if !c.matched && m.accountID == "" && len(q.Conditions) == 1 && q.Conditions[0].Column == "id" {
			m.accountID, _ = metadataUUID(q.Conditions[0].Value)
		}
		if !isID(m.accountID) || !q.matchesID(m.accountID) || len(q.Columns) != 1 || q.Columns[0] != "id" {
			return nil, errMetadataScope
		}
		return m.execute(ctx, m.tx, metadataTables[metaAccounts], q)
	}
	d := q.Data
	if !isID(m.accountID) || d["id"] != m.accountID {
		return nil, errMetadataScope
	}
	if c.matched && q.Operation == "update" && q.matchesID(m.accountID) && len(d) == 1 {
		var ref string
		err := m.tx.QueryRowContext(ctx, "SELECT credential_reference FROM mail_accounts WHERE id=? AND user_id=? AND status!='removing' FOR UPDATE", m.accountID, m.actor).Scan(&ref)
		if err != nil || ref != c.previous {
			return nil, errMetadataScope
		}
		c.locked = true
		return obj{"updatedCount": 1}, nil
	}
	if c.matched && (!c.locked || q.Operation != "update" || !q.matchesID(m.accountID)) || !c.matched && q.Operation != "insert" {
		return nil, errMetadataScope
	}
	a := c.authorized
	if d["userId"] != m.actor || d["providerType"] != c.input.Type || d["providerName"] != c.input.Name || d["address"] != strings.ToLower(strings.TrimSpace(a.Address)) || d["credentialReference"] != c.handle || d["status"] != "active" || text(d["authorizationSubject"]) != c.subject || encode(d["scopes"]) != encode(a.Credential.Scopes) {
		return nil, errMetadataScope
	}
	reference := "mail:" + newID()
	if err := m.job.service.insertCredential(ctx, m.tx, reference, "account", a.Credential, nil); err != nil {
		return nil, err
	}
	var subject any
	if a.AuthorizationSubject != "" {
		subject = a.AuthorizationSubject
	}
	var err error
	if c.matched {
		_, err = m.tx.ExecContext(ctx, `UPDATE mail_accounts SET address=?,display_name=?,credential_reference=?,authorization_subject=?,scopes=?,status='active',initial_sync_received_after=COALESCE(initial_sync_received_after,?),updated_at=? WHERE id=? AND user_id=?`, d["address"], d["displayName"], reference, subject, encode(d["scopes"]), d["initialSyncReceivedAfter"], d["updatedAt"], m.accountID, m.actor)
	} else {
		var selection any
		if d["syncFolderIds"] != nil {
			if encode(d["syncFolderIds"]) != "[]" {
				return nil, errMetadataScope
			}
			selection = "[]"
		}
		_, err = m.tx.ExecContext(ctx, `INSERT INTO mail_accounts(id,user_id,provider_type,provider_name,address,display_name,credential_reference,authorization_subject,scopes,status,initial_sync_received_after,automatic_sync_interval_minutes,sync_folder_ids,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,'active',?,?,?,?,?)`, m.accountID, m.actor, c.input.Type, c.input.Name, d["address"], d["displayName"], reference, subject, encode(d["scopes"]), d["initialSyncReceivedAfter"], number(d["automaticSyncIntervalMinutes"]), selection, d["createdAt"], d["updatedAt"])
	}
	if err != nil {
		return nil, err
	}
	c.saved = true
	if c.matched {
		return obj{"updatedCount": 1}, nil
	}
	return obj{"insertedCount": 1}, nil
}
