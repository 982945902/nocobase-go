package parity

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPostgresSkillsMutationParity(t *testing.T) {
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	if upstream != "" && packaged != "" {
		requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-agents")
	}
	original, candidate, password := postgresMutationPair(t)
	var want, got map[string]record
	originalOK := t.Run("original", func(t *testing.T) { want = exerciseSkillsMutations(t, original, password) })
	nativeOK := t.Run("native", func(t *testing.T) { got = exerciseSkillsMutations(t, candidate, password) })
	if !originalOK || !nativeOK {
		return
	}
	steps := make([]string, 0, len(want))
	for step := range want {
		steps = append(steps, step)
	}
	slices.Sort(steps)
	for _, step := range steps {
		expected := want[step]
		actual, ok := got[step]
		if !ok {
			t.Errorf("missing native observation for %s", step)
			continue
		}
		if len(actual) != len(expected) {
			t.Errorf("%s: different envelope field count", step)
		}
		for field, value := range expected {
			if nativeValue, ok := actual[field]; !ok || !reflect.DeepEqual(value, nativeValue) {
				t.Errorf("%s: %s differs from the reference", step, field)
			}
		}
	}
	if len(want) != len(got) {
		t.Error("different skill observation counts")
	}
}

func exerciseSkillsMutations(t *testing.T, admin testApp, password string) map[string]record {
	t.Helper()
	const library = "agents/skills"
	const global = "settings/agents/skillAttachments/global/default"
	const permissionSets = "authorization/permissionSets"
	const manager = "parity-skill-manager"
	const editor = "parity-skill-editor"
	const username = "parityskilleditor"
	const first = "---\nname: parity-local-skill\ndescription: First description\n---\n\nFirst revision.\n"
	const second = "---\nname: parity-local-renamed\ndescription: Updated description\n---\n\nSecond revision.\n"
	const deliveredFirst = "---\nname: parity-local-renamed\ndescription: \"First description\"\n---\n\nFirst revision.\n"
	const referencePath = "references/notes.md"
	const referenceText = "Local reference text.\n"
	const editedText = "Revised local reference text.\n"
	const adminContent = "---\nname: parity-admin-skill\ndescription: Administrator description\n---\n\nAdministrator skill.\n"
	observations := map[string]record{}
	identities := map[string]string{}
	request := func(app testApp, step, method, path string, body record, status int) record {
		t.Helper()
		return mutationRequest(t, app, step, method, path, body, "", "", status)
	}
	mutationKey := func() string { return fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()) }
	login := func(app testApp, user string) {
		t.Helper()
		request(app, "sign in "+user, http.MethodPost, "auth/sign-in/username", record{"username": user, "password": password}, 200)
	}
	assertFields := func(step string, body, fields record) {
		t.Helper()
		for field, value := range fields {
			if actual, ok := body[field]; !ok || !reflect.DeepEqual(actual, value) {
				t.Errorf("%s: unexpected %s", step, field)
			}
		}
	}
	observe := func(step string, body record) {
		t.Helper()
		observations[step] = normalizeSkillObservation(t, body, identities).(record)
	}
	refuse := func(app testApp, step, method, path string, body record, status int, reason string, fields record) {
		t.Helper()
		response := request(app, step, method, path, body, status)
		problem := mutationObject(t, response, "error")
		assertFields(step, problem, record{"code": float64(status), "reason": reason, "requestId": mutationRequestID})
		assertFields(step, problem, fields)
		mutationString(t, problem, "message")
		observe(step, response)
	}
	read := func(app testApp, step, method, path string, body record, status int, fields record) record {
		t.Helper()
		response := request(app, step, method, path, body, status)
		data := mutationObject(t, response, "data")
		assertFields(step, data, fields)
		observe(step, response)
		return data
	}
	user := newTestApp(t, admin.url)
	anon := newTestApp(t, admin.url)
	create := record{"content": first, "files": []any{record{"path": referencePath, "content": referenceText}}}
	refuse(anon, "anonymous skill create", http.MethodPost, library, create, 401, "AUTHENTICATION_REQUIRED", nil)
	login(admin, "parityroot")
	person := mutationObject(t, mutationRequest(t, admin, "create skill editor", http.MethodPost, "users", record{
		"username": username, "name": "Parity Skill Editor", "email": username + "@example.test", "password": password,
	}, mutationKey(), "", 201), "data")
	userID := mutationString(t, person, "id")
	identities[userID] = "<editor>"
	login(user, username)
	adminCreated := request(admin, "create administrator skill", http.MethodPost, library, record{"content": adminContent}, 201)
	adminSkill := mutationObject(t, adminCreated, "data")
	adminSkillID := mutationString(t, adminSkill, "id")
	identities[adminSkillID] = "<administrator-skill>"
	identities[mutationString(t, adminSkill, "createdById")] = "<administrator>"
	observe("create administrator skill", adminCreated)
	adminPath := library + "/" + url.PathEscape(adminSkillID)
	refuse(user, "member without a grant cannot read skills", http.MethodGet, adminPath, nil, 403, "FORBIDDEN", nil)
	refuse(user, "member without a grant cannot discover skills by editing", http.MethodPatch, adminPath, record{"content": first, "expectedRevision": 1, "files": []any{}}, 404, "SKILL_NOT_FOUND", nil)
	for _, role := range []struct {
		key    string
		grants []any
	}{
		{manager, []any{record{"resource": record{"type": "resource", "id": "agents.skills"}, "actions": []any{record{"action": "manage"}}}}},
		{editor, []any{
			record{"resource": record{"type": "resource", "id": "agents.skills"}, "actions": []any{record{"action": "read"}}},
			record{"resource": record{"type": "resource", "id": "agents.workspace"}, "actions": []any{record{"action": "edit.related"}}},
		}},
	} {
		mutationRequest(t, admin, "create "+role.key, http.MethodPost, permissionSets, record{
			"key": role.key, "title": role.key, "grants": role.grants,
		}, mutationKey(), "", 201)
		request(admin, "assign "+role.key, http.MethodPost, permissionSets+"/"+role.key+"/assignments", record{
			"id": role.key, "subject": record{"type": "user", "id": userID},
		}, 201)
	}
	file := func(text string) []any {
		return []any{record{"path": referencePath, "hash": fmt.Sprintf("%x", sha256.Sum256([]byte(text))), "size": float64(len(text)), "executable": false, "content": text}}
	}
	created := request(user, "create local skill", http.MethodPost, library, create, 201)
	skill := mutationObject(t, created, "data")
	skillID := mutationString(t, skill, "id")
	identities[skillID] = "<local-skill>"
	path := library + "/" + url.PathEscape(skillID)
	assertFields("create local skill", skill, record{"name": "parity-local-skill", "slug": "parity-local-skill", "description": "First description", "version": float64(1), "content": first, "files": file(referenceText), "createdById": userID, "updatedById": userID, "attachments": []any{}})
	observe("create local skill", created)
	request(admin, "revoke skill management", http.MethodDelete, permissionSets+"/"+manager+"/assignments/"+manager, nil, 204)

	refuse(user, "related editor cannot create", http.MethodPost, library, record{"content": "---\nname: parity-refused-skill\ndescription: Refused\n---\n\nRefused.\n"}, 403, "FORBIDDEN", nil)
	duplicate := func(name string) record {
		return record{"metadata": record{"field": "name", "reason": "taken", "problems": []any{record{
			"field": "name", "reason": "taken", "message": "Another skill is named " + name + "; choose another `name`.",
		}}}}
	}
	refuse(admin, "duplicate skill name", http.MethodPost, library, create, 400, "INVALID_REQUEST", duplicate("parity-local-skill"))
	unknownFiles := []any{record{"path": referencePath, "hash": fmt.Sprintf("%x", sha256.Sum256([]byte("never uploaded")))}}
	refuse(admin, "duplicate create checks the name before resolving files", http.MethodPost, library, record{"content": first, "files": unknownFiles}, 400, "INVALID_REQUEST", duplicate("parity-local-skill"))
	refuse(user, "duplicate rename checks the name before resolving files", http.MethodPatch, path, record{"content": adminContent, "expectedRevision": 1, "files": unknownFiles}, 400, "INVALID_REQUEST", duplicate("parity-admin-skill"))
	read(user, "creator can edit their own skill", http.MethodGet, path, nil, 200, record{"version": float64(1), "canEdit": true, "canDelete": false, "files": file(referenceText)})
	read(user, "creator can only read another skill", http.MethodGet, adminPath, nil, 200, record{"version": float64(1), "canEdit": false, "canDelete": false})
	patch := record{"content": second, "expectedRevision": 1, "note": "  Renamed and revised  ", "files": []any{record{"path": referencePath, "content": editedText}}}
	refuse(user, "related editor cannot edit another skill", http.MethodPatch, adminPath, patch, 403, "FORBIDDEN", nil)
	read(admin, "refused edit leaves other skill unchanged", http.MethodGet, adminPath, nil, 200, record{"version": float64(1), "content": adminContent})
	read(user, "creator saves a revision", http.MethodPatch, path, patch, 200, record{"version": float64(2), "name": "parity-local-renamed", "slug": "parity-local-renamed", "content": second, "files": file(editedText), "canEdit": true, "canDelete": false})
	stale := record{"content": first, "expectedRevision": 1, "files": []any{}}
	refuse(user, "stale save is refused", http.MethodPatch, path, stale, 409, "REVISION_CONFLICT", record{"metadata": record{"revision": float64(2)}})
	read(admin, "stale save leaves current revision unchanged", http.MethodGet, path, nil, 200, record{"version": float64(2), "content": second, "files": file(editedText)})
	read(user, "historical revision uses the current delivery name", http.MethodGet, path+"/versions/1", nil, 200, record{"version": float64(1), "name": "parity-local-skill", "content": deliveredFirst, "files": file(referenceText), "createdById": userID, "createdByName": "Parity Skill Editor"})
	refuse(user, "restoring the current version is refused", http.MethodPost, path+"/versions/2/restore", record{"expectedRevision": 2}, 400, "SKILL_VERSION_CURRENT", nil)
	read(user, "creator restores old content as a new revision", http.MethodPost, path+"/versions/1/restore", record{"expectedRevision": 2}, 200, record{"version": float64(3), "name": "parity-local-skill", "slug": "parity-local-skill", "content": first, "files": file(referenceText)})
	versions := request(user, "read version history", http.MethodGet, path+"/versions", nil, 200)
	history, ok := versions["data"].([]any)
	if !ok || len(history) != 3 {
		t.Fatal("expected three committed versions")
	}
	for index, note := range []any{"Restored version 1", "Renamed and revised", nil} {
		version, ok := history[index].(record)
		if !ok {
			t.Fatal("expected a version record")
		}
		assertFields("read version history", version, record{"version": float64(3 - index), "note": note, "createdById": userID})
	}
	observe("read version history", versions)

	selection := record{"skillIds": []any{adminSkillID, skillID}}
	read(admin, "replace global attachments in order", http.MethodPut, global, record{"skillIds": []any{adminSkillID, skillID, adminSkillID}}, 200, selection)
	refuse(user, "related editor cannot clear global attachments", http.MethodPut, global, record{"skillIds": []any{}}, 403, "FORBIDDEN", nil)
	refuse(admin, "unknown skill blocks global replacement", http.MethodPut, global, record{"skillIds": []any{skillID, "parity-missing-skill"}}, 400, "INVALID_REQUEST", record{"metadata": record{"skillIds": []any{"parity-missing-skill"}}})
	read(user, "refused replacements preserve global attachments", http.MethodGet, global, nil, 200, selection)
	attached := read(user, "global attachment is visible on the skill", http.MethodGet, path, nil, 200, record{"version": float64(3), "content": first, "files": file(referenceText)})
	attachments, ok := attached["attachments"].([]any)
	if !ok || len(attachments) != 1 {
		t.Fatal("expected one attachment on the local skill")
	}
	assertFields("global attachment is visible on the skill", mutationObject(t, record{"attachment": attachments[0]}, "attachment"), record{"scope": "global", "scopeId": "default"})
	archive := transferLocalSkillArchive(t, user, path, "parity-local-skill-v3.zip")
	refuse(user, "related editor cannot import a new skill", http.MethodPost, library+"/import", record{"archive": archive}, 403, "FORBIDDEN", nil)
	refuse(admin, "import cannot replace a skill by name", http.MethodPost, library+"/import", record{"archive": archive}, 400, "INVALID_REQUEST", duplicate("parity-local-skill"))
	refuse(user, "creator cannot delete without management", http.MethodDelete, path, nil, 403, "FORBIDDEN", nil)
	read(admin, "refused delete leaves skill and its attachment", http.MethodGet, path, nil, 200, record{"version": float64(3), "attachments": attachments, "canDelete": true})
	request(admin, "administrator deletes local skill", http.MethodDelete, path, nil, 204)
	refuse(user, "deleted skill is absent", http.MethodGet, path, nil, 404, "SKILL_NOT_FOUND", nil)
	refuse(user, "deleted skill history is absent", http.MethodGet, path+"/versions/1", nil, 404, "SKILL_NOT_FOUND", nil)
	read(user, "delete removes only the deleted skill attachment", http.MethodGet, global, nil, 200, record{"skillIds": []any{adminSkillID}})
	imported := request(admin, "import the local archive after deletion", http.MethodPost, library+"/import", record{"archive": archive, "note": "Recreated from the local archive"}, 201)
	importedSkill := mutationObject(t, imported, "data")
	importedID := mutationString(t, importedSkill, "id")
	if importedID == skillID || importedID == adminSkillID {
		t.Fatal("expected import to create a distinct skill")
	}
	identities[importedID] = "<imported-skill>"
	assertFields("import the local archive after deletion", importedSkill, record{"version": float64(1), "content": first, "files": file(referenceText), "attachments": []any{}, "canEdit": true, "canDelete": true})
	observe("import the local archive after deletion", imported)
	importedPath := library + "/" + url.PathEscape(importedID)
	read(user, "import commits archived content and note", http.MethodGet, importedPath+"/versions/1", nil, 200, record{
		"version": float64(1), "note": "Recreated from the local archive", "content": first, "files": file(referenceText),
	})
	request(admin, "delete the imported skill", http.MethodDelete, importedPath, nil, 204)

	list := request(user, "read remaining skills", http.MethodGet, library, nil, 200)
	entries, ok := list["data"].([]any)
	if !ok {
		t.Fatal("expected a skill list")
	}
	var remaining []any
	for _, entry := range entries {
		item := mutationObject(t, record{"skill": entry}, "skill")
		switch item["slug"] {
		case "parity-admin-skill":
			remaining = append(remaining, item)
		case "parity-local-skill", "parity-local-renamed", "parity-refused-skill":
			t.Error("refused or deleted local skill remains in the library")
		}
	}
	if len(remaining) != 1 {
		t.Fatal("expected the administrator's local skill to remain listed once")
	}
	assertFields("read remaining skills", mutationObject(t, list, "meta"), record{"total": float64(len(entries))})
	observe("remaining fixture skill", record{"data": remaining})
	return observations
}

func transferLocalSkillArchive(t *testing.T, app testApp, path, filename string) string {
	t.Helper()
	archiveRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, app.url+"/main/api/"+path+"/archive", nil)
	if err != nil {
		t.Fatal("could not create skill archive request")
	}
	archiveResponse, err := app.client.Do(archiveRequest)
	if err != nil {
		t.Fatal("skill archive request failed")
	}
	defer archiveResponse.Body.Close()
	media, _, mediaErr := mime.ParseMediaType(archiveResponse.Header.Get("Content-Type"))
	_, disposition, dispositionErr := mime.ParseMediaType(archiveResponse.Header.Get("Content-Disposition"))
	if archiveResponse.StatusCode != http.StatusOK || mediaErr != nil || media != "application/zip" || dispositionErr != nil || disposition["filename"] != filename {
		t.Fatal("expected the named skill ZIP download")
	}
	const limit = 16 << 10
	archive, err := io.ReadAll(io.LimitReader(archiveResponse.Body, limit+1))
	if err != nil || len(archive) == 0 || len(archive) > limit {
		t.Fatal("could not read the small fixture archive")
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	file, err := form.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal("could not create archive upload field")
	}
	if _, err := file.Write(archive); err != nil {
		t.Fatal("could not write archive upload field")
	}
	if err := form.Close(); err != nil {
		t.Fatal("could not complete multipart skill upload")
	}
	uploadRequest, err := http.NewRequestWithContext(t.Context(), http.MethodPost, app.url+"/main/api/agents/skills/uploads", &body)
	if err != nil {
		t.Fatal("could not create skill upload request")
	}
	uploadRequest.Header.Set("Origin", app.url)
	uploadRequest.Header.Set("Content-Type", form.FormDataContentType())
	uploadResponse, err := app.client.Do(uploadRequest)
	if err != nil {
		t.Fatal("skill upload request failed")
	}
	defer uploadResponse.Body.Close()
	if uploadResponse.StatusCode != http.StatusCreated {
		t.Fatalf("skill archive upload: HTTP %d, want 201", uploadResponse.StatusCode)
	}
	var envelope record
	decoder := json.NewDecoder(uploadResponse.Body)
	if err := decoder.Decode(&envelope); err != nil || decoder.Decode(new(any)) != io.EOF {
		t.Fatal("expected one skill upload response")
	}
	id := mutationString(t, mutationObject(t, envelope, "data"), "id")
	if id != fmt.Sprintf("%x", sha256.Sum256(archive)) {
		t.Fatal("uploaded archive identifier does not match the downloaded content")
	}
	return id
}

func normalizeSkillObservation(t *testing.T, value any, identities map[string]string) any {
	t.Helper()
	switch value := value.(type) {
	case record:
		result := make(record, len(value))
		for field, item := range value {
			switch field {
			case "createdAt", "updatedAt":
				if _, err := time.Parse(time.RFC3339Nano, mutationString(t, value, field)); err != nil {
					t.Fatalf("invalid %s timestamp", field)
				}
				result[field] = "<timestamp>"
			default:
				result[field] = normalizeSkillObservation(t, item, identities)
			}
		}
		return result
	case []any:
		result := make([]any, len(value))
		for i, item := range value {
			result[i] = normalizeSkillObservation(t, item, identities)
		}
		return result
	case string:
		if normalized, ok := identities[value]; ok {
			return normalized
		}
	}
	return value
}
