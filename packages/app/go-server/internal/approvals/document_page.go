package approvals

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"

	"nocobase.local/server/internal/authorization"
)

type documentList struct {
	actor, locale, fallback, ref, term string
	mine, management                   bool
	query                              url.Values
	statuses                           []string
	skip, size, total                  int
	counts                             map[string]int
	items                              []object
	people                             map[string]string
	page                               *ListPage
}

func (d *Directory) Documents(ctx context.Context, p *authorization.Permissions, q url.Values, locale, fallback string, result *ListPage) (object, error) {
	if d.service == nil {
		return nil, unavailable()
	}
	mine, ref := q.Get("mine") == "true", q.Get("refKey")
	management := !mine && p.Can(ctx, authorization.ActionAccess(documentsResource, "view"))
	if !mine && !management && ref == "" {
		return nil, denied()
	}
	page, size, err := managementPage(q)
	if err != nil {
		return nil, err
	}
	if lang := q.Get("locale"); lang != "" {
		locale = lang
	}
	if fallback == "" {
		fallback = "en-US"
	}
	l := documentList{actor: p.Principal().ID, locale: locale, fallback: fallback, ref: ref, term: strings.TrimSpace(q.Get("q")), mine: mine, management: management, query: q, skip: (page - 1) * size, size: size, counts: map[string]int{"all": 0, "running": 0, "returned": 0, "finished": 0}, people: map[string]string{}, items: []object{}, page: result}
	for _, status := range strings.Split(q.Get("status"), ",") {
		if status != "" {
			l.statuses = append(l.statuses, status)
		}
	}
	tx, err := d.service.host.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	includePlugin := mine && ref == "" && q.Get("status") == "returned" && q.Get("includePluginDrafts") == "true"
	if (mine || ref != "") && !q.Has("versionNo") && (includePlugin || l.matches("draft")) {
		if err := l.read(ctx, tx, true, includePlugin); err != nil {
			return nil, err
		}
	}
	if !mine || len(l.statuses) == 0 || slices.ContainsFunc(l.statuses, func(s string) bool { return s != "draft" }) {
		if err := l.read(ctx, tx, false, false); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	meta := object{"page": page, "pageSize": size, "total": l.total}
	if !mine {
		meta["counts"] = l.counts
	}
	return object{"mine": mine, "actor": l.actor, "management": management, "rows": l.items, "people": l.people, "meta": meta}, nil
}

func (l *documentList) matches(status string) bool {
	return len(l.statuses) == 0 || slices.Contains(l.statuses, status)
}

func (l *documentList) count(status string, n int) {
	if status != "draft" && !l.mine {
		l.counts["all"] += n
		if status == "running" || status == "returned" {
			l.counts["running"] += n
			if status == "returned" {
				l.counts["returned"] += n
			}
		} else {
			l.counts["finished"] += n
		}
	}
}

const listWaiting = `COALESCE((SELECT n.started_at FROM approval_flow_node_runs n WHERE n.run_id=r.id AND n.status='active' ORDER BY n.id LIMIT 1),(SELECT max(e.at) FROM approval_flow_events e WHERE e.run_id=r.id),r.started_at)`

func (l *documentList) read(ctx context.Context, tx *sql.Tx, draft, plugin bool) error {
	q := l.query
	args := []any{}
	from := ` FROM approval_flow_runs r JOIN approval_flow_documents d ON d.id=r.document_id JOIN approval_flow_versions v ON v.id=r.version_id WHERE r.latest=true`
	status, order := "r.status", "r.started_at DESC,r.id DESC"
	if draft {
		from = ` FROM approval_flow_documents d JOIN approval_flows f ON f.key=d.approval_key JOIN approval_flow_versions v ON v.id=f.current_version_id WHERE v.state='ready' AND d.status='draft'`
		status, order = "d.status", "d.id ASC"
		if plugin {
			from += " AND d.plugin_source IS NOT NULL"
		} else if l.mine && q.Get("status") == "draft" && q.Get("includePluginDrafts") == "false" {
			from += " AND d.plugin_source IS NULL"
		}
		if !l.management {
			from += " AND d.applicant_id=?"
			args = append(args, l.actor)
		}
		if l.ref == "" && l.term != "" {
			from += " AND strpos(lower(d.title),lower(?))>0"
			args = append(args, l.term)
		}
	} else {
		if l.mine {
			if l.ref != "" {
				from += " AND d.applicant_id=?"
			} else {
				from += " AND r.initiator_id=?"
			}
			args = append(args, l.actor)
		} else if !l.management {
			from += ` AND (d.applicant_id=? OR EXISTS(SELECT 1 FROM approval_flow_runs h JOIN approval_flow_tasks t ON t.run_id=h.id WHERE h.document_id=d.id AND t.assignee_id=?))`
			args = append(args, l.actor, l.actor)
		}
		if q.Has("versionNo") {
			no, err := approvalInteger(q.Get("versionNo"))
			if err != nil {
				return err
			}
			from += " AND v.no=?"
			args = append(args, no)
		}
		if !l.mine {
			switch q.Get("sort") {
			case "ended":
				order = "CASE WHEN r.status NOT IN ('running','returned') THEN r.ended_at END DESC NULLS LAST," + order
			case "waiting":
				since := "r.started_at"
				if l.management {
					since = listWaiting
				}
				order = "CASE WHEN r.status IN ('running','returned') THEN " + since + " END ASC NULLS LAST,CASE WHEN r.status NOT IN ('running','returned') THEN r.started_at END DESC,r.id DESC"
			}
		}
	}
	if key := q.Get("approvalKey"); key != "" {
		from += " AND d.approval_key=?"
		args = append(args, key)
	}
	if l.ref != "" {
		from += " AND d.ref_key=?"
		args = append(args, l.ref)
	} else if !draft && l.term != "" {
		var err error
		from, args, err = titleSearch(ctx, tx, from, args, l.term, !l.mine)
		if err != nil {
			return err
		}
	}
	dynamic := l.ref != "" || draft && l.term != ""
	offset, limit := 0, 200
	if !dynamic {
		rows, err := tx.QueryContext(ctx, "SELECT "+status+",count(*)"+from+" GROUP BY "+status, args...)
		if err != nil {
			return err
		}
		var count int
		for rows.Next() {
			var state string
			var n int
			if err := rows.Scan(&state, &n); err != nil {
				rows.Close()
				return err
			}
			l.count(state, n)
			if draft || l.matches(state) {
				count += n
			}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		l.total += count
		offset = min(l.skip, count)
		l.skip -= offset
		limit = min(l.size-len(l.items), count-offset)
		if limit == 0 {
			return nil
		}
		if !draft && len(l.statuses) > 0 {
			from += " AND r.status IN (SELECT value FROM jsonb_array_elements_text(CAST(? AS jsonb)))"
			args = append(args, jsonText(l.statuses))
		}
	}
	cols := "d.id,d.approval_key,d.data,d.ref_key,d.plugin_source,v.id,d.applicant_id,d.title,d.localized_titles"
	if !draft {
		cols = `d.id,d.approval_key,d.data,d.ref_key,d.plugin_source,v.id,r.initiator_id,r.title,r.localized_titles,r.id,r.status,r.current_node_key,r.revision_cause,r.started_at,r.ended_at`
		if l.management {
			cols += `,(SELECT max(e.at) FROM approval_flow_events e WHERE e.run_id=r.id),(SELECT n.started_at FROM approval_flow_node_runs n WHERE n.run_id=r.id AND n.status='active' ORDER BY n.id LIMIT 1), (SELECT jsonb_agg(jsonb_build_array(t.assignee_id,t.status) ORDER BY t.id) FROM approval_flow_tasks t WHERE t.run_id=r.id AND t.kind<>'cc' AND t.status IN ('unassigned','waiting','pending'))`
		} else if l.ref != "" && !l.mine {
			cols += `,(SELECT jsonb_agg(DISTINCT t.node_key) FROM approval_flow_tasks t JOIN approval_flow_runs h ON h.id=t.run_id WHERE h.document_id=d.id AND t.assignee_id=?)`
			args = append([]any{l.actor}, args...)
		}
	}
	stmt := "SELECT " + cols + from + " ORDER BY " + order + " LIMIT ? OFFSET ?"
	for {
		n, err := l.batch(ctx, tx, draft, dynamic, stmt, append(args, limit, offset)...)
		if err != nil {
			return err
		}
		if !dynamic || n < limit {
			return nil
		}
		offset += n
	}
}

func (l *documentList) batch(ctx context.Context, tx *sql.Tx, draft, dynamic bool, stmt string, args ...any) (int, error) {
	rows, err := tx.QueryContext(ctx, stmt, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type entry struct {
		doc                document
		r                  run
		last, since        any
		assignees, columns []string
		unassigned         bool
	}
	var entries []entry
	var ids []int64
	var people []string
	for rows.Next() {
		var e entry
		var raw string
		var titles, extra sql.NullString
		doc, r := &e.doc, &e.r
		columns := []any{&doc.ID, &doc.Key, &raw, &doc.Ref, &doc.Plugin, &r.VersionID, &doc.Applicant, &doc.Title, &titles}
		if draft {
			r.Status = "draft"
		} else {
			columns = append(columns, &r.ID, &r.Status, &r.Current, &r.Cause, &r.Started, &r.Ended)
			if l.management {
				columns = append(columns, &e.last, &e.since, &extra)
			} else if !l.mine && l.ref != "" {
				columns = append(columns, &extra)
			}
		}
		if err := rows.Scan(columns...); err != nil {
			return 0, err
		}
		if err := decodeStoredJSON(raw, &doc.Values); err != nil {
			return 0, err
		}
		doc.Status = r.Status
		if titles.Valid {
			if err := decodeStoredJSON(titles.String, &doc.LocalizedTitles); err != nil {
				return 0, err
			}
		}
		if extra.Valid {
			if l.management {
				var seats [][2]string
				if err := json.Unmarshal([]byte(extra.String), &seats); err != nil {
					return 0, err
				}
				seen := map[string]bool{}
				for _, seat := range seats {
					e.unassigned = e.unassigned || seat[1] == "unassigned"
					if who := seat[0]; who != "" && !seen[who] {
						e.assignees = append(e.assignees, who)
						seen[who] = true
						people = append(people, who)
					}
				}
			} else if err := json.Unmarshal([]byte(extra.String), &e.columns); err != nil {
				return 0, err
			}
		}
		entries = append(entries, e)
		ids = append(ids, r.VersionID)
		people = append(people, doc.Applicant)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(entries) == 0 {
		return 0, nil
	}
	versions, err := listVersions(ctx, tx, "SELECT CAST(value AS bigint) FROM jsonb_array_elements_text(CAST(? AS jsonb))", jsonText(ids))
	if err != nil {
		return 0, err
	}
	refs := map[string]string{}
	if err := approvalPeople(ctx, tx, people, refs); err != nil {
		return 0, err
	}
	for _, who := range people {
		if _, ok := refs[who]; !ok {
			refs[who] = who
		}
	}
	for _, e := range entries {
		doc, r := e.doc, e.r
		v, ok := versions[r.VersionID]
		if !ok || v.def.Key != doc.Key {
			return 0, errors.New("missing approval document version")
		}
		m := v.model
		cols := e.columns
		if draft {
			cols = []string{"start"}
			doc.Values = m.listDraftValues(doc.Values)
		} else if l.management {
			cols = []string{"start", "resubmit"}
			for key := range m.Places {
				cols = append(cols, key)
			}
		} else if l.actor == doc.Applicant {
			cols = append(cols, applicantColumns(m, r.Status)...)
		}
		access := m.access(cols, "")
		if draft {
			lang := l.locale
			templates := asObject(m.Approval["localizedTitles"])
			if templates[lang] == nil && templates[l.fallback] != nil {
				lang = l.fallback
			}
			doc.Title = nameForDocument(m, doc, object{"nickname": refs[doc.Applicant]}, visibleValues(doc.Values, access), lang)
			doc.LocalizedTitles = nil
		}
		if dynamic {
			if l.ref != "" && m.visibleReference(doc) != l.ref {
				continue
			}
			if l.term != "" {
				if draft {
					if !strings.Contains(doc.Title, l.term) {
						continue
					}
				} else {
					needle := strings.ToLower(l.term)
					title := doc.Title
					if !m.safeTemplate(asString(m.Approval["title"]), true) {
						title = asString(m.card(doc.Key, "en-US")["name"]) + " #" + id(doc.ID)
					}
					if !strings.Contains(strings.ToLower(title), needle) && id(doc.ID) != l.term && (l.mine || !strings.Contains(strings.ToLower(refs[doc.Applicant]), needle)) {
						continue
					}
				}
			}
			l.count(r.Status, 1)
			if !draft && !l.matches(r.Status) {
				continue
			}
			l.total++
			if l.skip > 0 {
				l.skip--
				continue
			}
			if len(l.items) >= l.size {
				continue
			}
		}
		item, release := listSummary(m, doc, r, doc.Applicant, v.def.No, access, "", l.locale, l.fallback)
		l.people[doc.Applicant] = refs[doc.Applicant]
		if draft {
			item["pluginDraft"] = doc.Plugin.Valid
			release.title = doc.Title
		} else if l.management {
			for _, who := range e.assignees {
				l.people[who] = refs[who]
			}
			item["activity"] = object{"assignees": e.assignees, "unassigned": e.unassigned, "lastActionAt": timestamp(e.last), "waitingSince": timestamp(e.since)}
		}
		l.items = append(l.items, item)
		l.page.items = append(l.page.items, release)
	}
	return len(entries), nil
}

func (m workflow) listDraftValues(stored object) object {
	access := m.access(nil, "start")
	values := object{}
	trusted := stringsOf(stored["__approvalDraftTrusted"])
	defaults := stringsOf(stored["__approvalDraftDefaults"])
	for name, value := range stored {
		field := m.field(name)
		if field == nil {
			continue
		}
		level := access[name]
		editable := level == "edit" || level == "req"
		_, hasDefault := field["defaultValue"]
		serverDefault := hasDefault && (level == "read" || field["nullable"] == false) && (slices.Contains(defaults, name) || stored["__approvalDraftDefaults"] == nil && level == "read" && field["nullable"] == false)
		if value == nil && field["nullable"] == false && !asBool(field["readOnly"]) && editable {
			values[name] = nil
			continue
		}
		if !slices.Contains(trusted, name) && (asBool(field["readOnly"]) || !editable && !serverDefault) {
			continue
		}
		if checkField(field, name, value) == nil {
			values[name] = value
		}
	}
	return values
}
