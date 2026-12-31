package tsroutes

import (
	"errors"
	"path/filepath"
	"strings"
)

const ApprovalsPlugin = "@nocobase/app-plugin-approvals"

func approvalsSource(directory, path, text string) (string, error) {
	rel, err := filepath.Rel(directory, path)
	if err != nil {
		return "", err
	}
	part := func(from, to string) string {
		_, tail, ok := strings.Cut(text, from)
		section, _, end := strings.Cut(tail, to)
		if !ok || !end {
			err = errors.New("missing approvals module section: " + from)
		}
		return from + section
	}
	switch strings.TrimSuffix(filepath.ToSlash(rel), filepath.Ext(rel)) {
	case "index":
		return part("export { default }", "export { approvalFunctionsToken"), err
	case "providers/approval-flows":
		return `import { ServiceProvider } from '@nocobase/service-provider';
import { PACKAGE_NAME } from '../../shared/names.js';
import { ApprovalExtensionRegistry } from '../spi.js';
import { approvalExtensionsToken } from '../tokens.js';
` + part("export class ApprovalFlowsProvider", "  private configProblems:") + part("  public override register()", "    this.app.container.singleton(approvalsConfigToken,") + "  }\n}", err
	case "spi":
		return `import { corePolicies } from './engine/policies.js';
import { applicant } from './engine/assignees.js';
import { ApprovalNodeTypes } from './node-types.js';
` + part("export class ApprovalAccessRegistry", "/**") + part("export class ApprovalExtensionRegistry", "import type {\n  TaskActionHandler,"), err
	case "providers/runtime":
		return `import { ServiceProvider } from '@nocobase/service-provider';
import { PACKAGE_NAME } from '../../shared/names.js';
import { approvalViewsToken, approvalExtensionsToken, approvalFunctionsToken, approvalManagementToken } from '../tokens.js';
import { authorizationToken } from '@nocobase/app-plugin-authorization';
import { ApprovalFunctions } from '../code/functions.js';
import { ApprovalViews } from '../documents/views.js';
import { ApprovalManagement } from '../definitions/management.js';
` + part("export class ApprovalFlowsRuntimeProvider", "  private jobs:") + part("  public override register()", "    container.singleton(") + part("    container.singleton(approvalFunctionsToken,", "    container.singleton(approvalLifecycleRuntimeToken,") + `    container.singleton(approvalViewsToken, () => new ApprovalViews(container.resolve(approvalExtensionsToken)));
    container.singleton(approvalManagementToken, () => new ApprovalManagement({
` + part("        roles: async () =>", "        engine: () =>") + `    }));
  }
}`, err
	case "documents/views":
		return `import { approvalPicker } from 'nocobase-tsroutes:bridge';
import { people } from './views/people.js';
import { startable, startForm } from './views/start.js';
import { counts, taskGroups, tasks } from './views/tasks.js';
import { documents } from './views/document-list.js';
import { events } from './views/timeline.js';
export class ApprovalViews {
  constructor(extensions) {
    this.context = Object.assign(() => approvalPicker(), { options:{extensions} });
  }
` + part("  public events(", "  /** The business caller authorizes") + part("  public startable(", "  public hasStartablePeopleField(") + part("  public hasStartablePeopleField(", "  public relationOptions(") + part("  public documents(", "  /** Whether the viewer has a task to act on") + part("  public hasOpenTask(", "  /** The task after") + `}
async function hasOpenTask(read) { return (await read()).open === true; }
async function hasStartablePeopleField(read, key) { return (await read()).startable === key; }`, err
	case "documents/views/start":
		return `import { modelText } from '../../engine/titles.js';
import { fieldAccess } from '../fields.js';
import { modelDisplay } from '../display.js';
import { fieldViews } from '../../../shared/field-display.js';
import { parseDocumentModel, modelFields } from '../../../shared/definition/model.js';
import { ApprovalFlowsError } from '../../errors.js';
import { temporalDefault } from '../../../shared/definition/field-model.js';
` + part("export async function startable(", "  const models = await ctx.currentModels(") + `  const {items} = await ctx();
  return items.map(({key, labels}) => {
    const locales = new Map();
    for (const [path, text] of Object.entries(labels)) {
      if (path.startsWith('locales/')) locales.set(path.slice(8, -5), JSON.parse(text));
    }
    return card({key, approval: JSON.parse(labels['approval.json']), locales}, viewer.locale);
  });
}
` + part("function card(", "  const model = await ctx.options.engine.startable(") + `  const snapshot = await ctx();
  if (snapshot.disabled) {
    if (snapshot.plugin) throw new ApprovalFlowsError('NO_CURRENT_VERSION', 'This approval requires a validated current version.', {key});
    throw new ApprovalFlowsError('APPROVAL_DISABLED', 'Approval "' + key + '" is disabled or has no current version.', {key});
  }
  if (snapshot.denied) throw new ApprovalFlowsError('NOT_INITIATOR', 'You cannot start approval "' + key + '".', {key});
  if (snapshot.key !== key || snapshot.actor.id !== viewer.id) throw new Error('Invalid approval start form');
  const model = {
    approval: snapshot.approval, versionId: snapshot.versionId, revision:snapshot.revision,
    locales: new Map(Object.entries(snapshot.texts)), start: {draft:snapshot.draft},
    columnFields: column => { if (column !== 'start') throw new Error('Invalid start column'); return Object.entries(snapshot.access); },
    documentModel: parseDocumentModel(JSON.stringify({fields:snapshot.fields})),
  };
` + part("  const description = model.approval.description", "  const actor = formFields.some(usesActor)") + `  const actor = snapshot.actor, receipt = snapshot.receipt;
` + strings.NewReplacer("new Date()", "new Date(snapshot.now)", "await versionNo(ctx, model.versionId)", "snapshot.versionNo", "temporalDefault(source, defaultTime, viewer.timeZone)", "temporalDefault(source, source.type === 'timestamp' || source.type === 'datetimeTz' ? defaultTime : new Date(snapshot.wall))", "...(await formPage(ctx, model, 'start', viewer.locale))", "ui:null").Replace(part("  const createdDocumentId =", "export async function hasStartablePeopleField(")), err
	case "documents/fields":
		return part("const RANK:", "/** Every column") + part("export function fieldAccess(", "/** The values of the visible fields"), err
	case "documents/views/timeline":
		return `import {ApprovalFlowsError} from '../../errors.js';
const fail = (code, message, details = {}) => { throw new ApprovalFlowsError(code, message, details); };
const iso = value => new Date(value).toISOString();
const idOf = value => value == null ? undefined : String(value);
` + part("const TRACED_PEOPLE =", "  const db = ctx.db();") + `  const db = await ctx();
  if (db.missing && viewer.canView) fail('DOCUMENT_NOT_FOUND', 'There is no such document.', {documentId});
  if (db.missing || db.denied) fail('NOT_PARTICIPANT','You do not take part in this document.');
  if (db.empty) return {data:[], meta:{}};
  if (db.invalidToken) fail('INVALID_ARGUMENT','The page token is not valid.', {fieldViolations:[{field:'pageToken',description:'Not a page token.'}]});
  if (db.actor !== viewer.id || viewer.canManage !== db.canManage || db.rows.length > page.pageSize) throw new Error('Invalid timeline scope');
  const shown = db.rows, runs = Object.values(db.runs), seats = db.seats;
  const payloads = shown.map(row => row.payload);
  const namesPeople = action => action === 'transfer';
  const signingActions = new Set(['approve','reject','done','return']);
` + part("  const seatById =", "  const refs = await userRefs(") + `  const refs = new Map(Object.entries(db.people).map(([id,nickname]) => [id,{id,nickname}]));
` + part("  const people = (ids:", "  const models = new Map") + `  const data = [];
  for (const [index, row] of shown.entries()) {
    const run = runById.get(row.runId), eventData = payloads[index];
    if (row.action === 'resolve') {
` + part("        const traces = tracesOf(eventData);", "      if (snapshot)") + part("    // The people a seat change names", "      nodeName: row.nodeKey") + `      nodeName: row.nodeName ?? null,
` + part("      taskId: idOf(row.taskId)", "  const last = shown[") + `  return {data, meta:db.next ? {nextPageToken:db.next} : {}};
}`, err
	case "documents/views/shared":
		return `import { ApprovalFlowsError } from '../../errors.js';
` + part("export const LIVE_RUN_STATUSES:", "const MAX_BIGINT =") + part("export const iso =", "export function encodeToken("), err
	case "documents/views/presentation":
		return `import { modelText } from '../../engine/titles.js';
` + part("export function nodeName(", "export async function formPage("), err
	case "documents/views/detail":
		_, detail, ok := strings.Cut(text, "export function copyView(")
		if !ok {
			return "", errors.New("missing approval copy view")
		}
		return `import { iso, idOf } from './shared.js';
import { nodeName } from './presentation.js';
` + "export function copyView(" + detail, nil
	case "documents/views/summary":
		return `import { modelText, documentSummary } from '../../engine/titles.js';
import { modelFields, parseDocumentModel } from '../../../shared/definition/model.js';
import { fieldAccess } from '../fields.js';
import { modelDisplay } from '../display.js';
import { iso, fail, revisionCauseOf } from './shared.js';
import { nodeName } from './presentation.js';
export function listModel(entry, column) {
  return {
    key: entry.run.approvalKey,
    approval: entry.approval, locales: new Map(Object.entries(entry.labels)),
    documentModel: parseDocumentModel(JSON.stringify({fields:entry.fields})),
    places: new Map(Object.entries(entry.nodes).map(([key,node]) => [key,{node}])),
    columnFields: key => {
      if (key !== column) throw new Error('Invalid approval column');
      return new Map(Object.entries(entry.access));
    },
  };
}
` + part("export function summaryOf(", "    refKey: visibleReference(") + `    refKey: null,
` + part("    approvalKey: run.approvalKey,", "    title: visibleTitle(") + `    title: '',
` + part("    ...summaryFields(model, document.values, columns, locale),", "  return { summary, summaryTitles, summaryDisplay };") + "  return { summary, summaryTitles, summaryDisplay };\n}", err
	case "documents/views/document-list":
		return `import { modelText } from '../../engine/titles.js';
import { listModel, summaryFields, summaryOf } from './summary.js';
import { LIVE_RUN_STATUSES, iso } from './shared.js';
` + part("export async function documents(", "  const db = ctx.db();") + `  const page = await ctx();
  if (page.actor !== viewer.id || page.mine !== query.mine || page.management !== (!query.mine && viewer.canView) || page.rows.length > query.pageSize) throw new Error('Invalid document scope');
  const refs = new Map(Object.entries(page.people).map(([id,nickname]) => [id,{id,nickname}]));
  const data = [];
  for (const entry of page.rows) {
    const { run, values, activity } = entry;
    const model = listModel(entry, 'start');
    const document = { id:run.documentId, applicantId:run.initiatorId, values };
    if (run.status === 'draft') {
      const draft = document;
` + part("      const fields = summaryFields(", "        refKey: visibleReference(") + `        refKey: null,
` + part("        approvalKey: model.key,", "        title: draftTitle(") + `        title: '',
` + strings.Replace(part("        ...fields,\n        status: 'draft',", "    const { run } = item;"), "isPluginDraft(document)", "entry.pluginDraft", 1) + `    const summary = summaryOf(ctx, run, document, model, refs, entry.versionNo, ['start'], viewer.locale);
    const seen = activity && {...activity, assignees:(activity.assignees ?? []).map(id => refs.get(id))};
    const waiting = activity !== undefined;
    const since = iso(activity?.waitingSince);
` + part("    data.push({\n      ...summary,", "  return data;") + `  return {data, meta:page.meta};
}`, err
	case "documents/views/tasks":
		return `import {modelText} from '../../engine/titles.js';
import { fail } from './shared.js';
import { copyView, taskView } from './detail.js';
import { summaryOf, listModel } from './summary.js';
` + part("function batchView(", "async function taskItems(") + part("export async function tasks(", "  const db = ctx.db();") + `  const page = await ctx();
  if (page.invalidToken) fail('INVALID_ARGUMENT', 'The page token is not valid.', {fieldViolations:[{field:'pageToken',description:'Not a page token.'}]});
  if (page.actor !== viewer.id || page.box !== query.box || page.rows.length > query.pageSize) throw new Error('Invalid task scope');
  const refs = new Map(Object.entries(page.people).map(([id,nickname]) => [id,{id,nickname}]));
  const locale = viewer.locale, items = [], managing = false;
  for (const entry of page.rows) {
    const { task, run, versionNo, recipient } = entry;
    if (task.assigneeId !== viewer.id) throw new Error('Invalid task assignee');
    const model = listModel(entry, task.nodeKey);
` + part("    const copy = copyView(model, task, run.seq, locale);", "    const recipient = recipients.get(") + part("    const transferredTo = recipient && refs.get(recipient);", "        documents.get(String(run.documentId)),") + `        { id:run.documentId, values:entry.values }, model, refs, versionNo, [task.nodeKey], locale,
      ),
      ui: null,
    });
  }
  return {data:items, meta:page.meta};
}
export async function counts(read) {
  const {pending, toRevise, ccUnread} = await read();
  return {pending, toRevise, ccUnread};
}
export async function taskGroups(read, viewer) {
  const { groups: totals } = await read();
  const pending = new Map(), unread = new Map(), models = new Map();
  const handled = [], copied = [], started = [], open = [];
  for (const row of totals) {
    const {approvalKey, name, icon, names} = row;
    if (row.pending) pending.set(approvalKey, row.pending);
    if (row.done) handled.push(row);
    if (row.copied) { copied.push(row); unread.set(approvalKey, row.unread); }
    if (row.started) {
      started.push(row);
      if (row.running) open.push({ approvalKey, status:'running', total:row.running });
      if (row.returned) open.push({ approvalKey, status:'returned', total:row.returned });
      if (row.drafts) open.push({ approvalKey, status:'draft', total:row.drafts, pluginSource:null });
      if (row.assigned) open.push({ approvalKey, status:'draft', total:row.assigned, pluginSource:true });
    }
    if (name) {
      const locales = new Map(Object.entries(names ?? {}).map(([locale, title]) => [locale, { [name]: title }]));
      models.set(approvalKey, {approval:{name,icon},locales});
    }
  }
` + part("  const boxes: Record<string, ReadonlyMap<string, GroupCounts>>", "  for (const provider of ctx.options.extensions?.boxes.values()") + part("  boxes['mine'] = new Map(", "/** Whether the viewer has a task to act on"), err
	case "engine/titles":
		return part("export function jsonValue(", "function printable(") + part("export function modelText(", "export const text =") + part("export function documentSummary(", "/** Values from a request"), err
	case "routes/center-support":
		return "import {apiErrorResponse} from '@nocobase/app-server/router';\n" + part("export const PARTICIPANTS =", "export const changed:") + part("export const notFound =", "export const decided ="), err
	case "documents/views/people":
		mapping := part("  const mapped: ApprovalPerson[]", "  if (ctx.options.extensions?.seatResolver?.enrich)")
		mapping = strings.NewReplacer("maskEmail(row.email)", "row.email", "(namesakes.get(row.name) ?? 0) > 1", "row.ambiguous").Replace(mapping)
		return `export async function people(read, q, pageSize, { detailed, disabled }) {
  const snapshot = await read();
  if (disabled || snapshot.detailed !== detailed || !snapshot.rows || snapshot.rows.length > pageSize) throw new Error('Invalid approval picker scope');
  const rows = snapshot.rows;
  const roles = detailed ? new Map(rows.map(row => [row.id, row.roles])) : undefined;
` + mapping + "  return mapped;\n}", err
	case "code/functions":
		return `import { approvalViews } from 'nocobase-tsroutes:bridge';
export class ApprovalFunctions {
  private get functions() { return approvalViews().map(view => ({view})); }
` + part("  public list(): ApprovalFunctionView[]", "\n}") + "\n}", err
	case "definitions/env":
		return `import {envApplies, envFields, envRequired, nodeType, START_CONFIG_SCHEMA} from '../../shared/definition/node-types.js';
` + part("export function listFields(", "/** A draft may still have an incomplete flow") + part("export function missingEnv(", "/** Summarizes personnel diagnostics"), err
	case "engine/assignees":
		return "import { z } from 'zod';\n" + part("export function scopeLookup(", "type Position ="), err
	case "definitions/management":
		return `import * as overviewOps from './management/overview.js';
import * as settingsOps from './management/settings.js';
import * as versionsOps from './management/versions.js';
import { scopeLookup } from '../engine/assignees.js';
export class ApprovalManagement {
  constructor(options) { this.options = options; this.context = {options, usesScope:scopeLookup(options.extensions?.checks()), review:(...args) => this.review(...args)}; }
` + part("  public list(", "  /** The fields of an approval") + part("  public fields(", "  /** What the designer offers") + part("  public initiators(", "  /** The approval's row;") + part("  public roles():", "  /** A version as the editor") + part("  public remove(", "  public version(") + part("  protected async review(", "  protected activated(") + part("  public settings(", "  /** Enables or disables an approval") + part("  public patchSettings(", "  /**\n   * Who can start the approval now") + "}", err
	case "definitions/management/shared":
		return `import { ApprovalFlowsError } from '../../errors.js';
import { deferRead } from 'nocobase-tsroutes:bridge';
export async function readManagement(key) {
  const db = await deferRead();
  if (db.key !== key) throw new Error('Approval flow key mismatch');
  if (!db.flow) throw notFound(key);
  return db;
}
export function userRefs(db, ids) {
  return new Map(ids.filter(Boolean).map(id => [id, {id, nickname:db.people[id] || id}]));
}
` + part("export const iso =", "export function draftChanged("), err
	case "definitions/management/settings":
		return `import { readManagement, userRefs, iso } from './shared.js';
import { ApprovalFlowsError } from '../../errors.js';
import { selectedVersion } from './rows.js';
` + part("export async function initiators(", "  const db = ctx.db();") + `  const db = await readManagement(key);
  if (typeof from === 'number') selectedVersion(db, key, from);
  const {rows, total} = db;
` + part("    return {\n      data: rows.map((user)", "  const ids = new Set<string>();") + `
` + part("export async function settings(", "  const db = ctx.db();") + `  const db = await readManagement(key);
  const row = db.settings;
` + strings.ReplaceAll(part("  const refs = await userRefs(db, [row?.updatedById]);", "export async function patchSettings("), "ctx.options.config.", "db.config.") + part("export async function patchSettings(", "  await ctx.options.lock(") + `  const db = await readManagement(key);
  const {flow, settings:row, current} = db;
  if (db.actor.id !== actor.id || !actor.canActivate) throw new Error('Approval actor mismatch');
` + part("      if (\n        input.currentVersionId !== undefined", "      const current =") + `  if (input.enabled) {
` + strings.Replace(part("      if (!current || needsReview(", "      // Used built-in flows"), "await settingsRow(db, key)", "row", 1) + `  }
  if (row.revision !== input.revision) throw new ApprovalFlowsError(
    'SETTINGS_CHANGED', 'Approval settings changed. Refresh before editing.', {key, revision:row.revision});
  if (row.enabled === input.enabled) return row;
  return {...row, enabled:input.enabled, revision:row.revision + 1, updatedBy:db.actor, updatedAt:db.now};
}`, err
	case "definitions/management/rows":
		_, body, ok := strings.Cut(text, "export async function versionViews(")
		if !ok { return "", errors.New("missing approval version mapper") }
		return `import {iso, userRefs} from './shared.js';
import {scopeValues} from '../../../shared/user-scope.js';
import {ApprovalFlowsError} from '../../errors.js';
` + part("export function envIds(", "export async function selectedVersion(") + `export function selectedVersion(db, key, no) {
  if (no !== undefined) versionRow({versions:db.selection === undefined ? [] : [{no:db.selection}]}, key, no);
  const version = db.selection === undefined ? undefined : db;
` + part("  if (!version || version.key !== key)", "export async function flowRow(") + `export function versionRow(db, key, no) {
  const row = db.versions.find(row => row.no === no);
` + part("  if (!row)\n    throw new ApprovalFlowsError(\n      'VERSION_NOT_FOUND'", "/** Running and returned documents") + "export async function versionViews(" + body, err
	case "definitions/deliveries":
		_, mapper, ok := strings.Cut(text, "    data: rows.map(")
		if !ok { return "", errors.New("missing approval delivery mapper") }
		return part("export async function listDeliveries(", "  const repository = db.repository<DeliveryRow>") + `  const rows = db.deliveries;
  return {
    data: rows.map(` + strings.Replace(mapper, "await repository.count({ filter: { key } })", "db.total", 1), err
	case "definitions/management/versions":
		return `import { readManagement, userRefs, iso } from './shared.js';
import { versionViews, versionRow, envView, envIds } from './rows.js';
import { listDeliveries } from '../deliveries.js';
import { missingEnv, referencedEnv } from '../env.js';
import { operations, mergeAccess } from '../../code/hook-access.js';
import { dataOperations } from '../../../shared/definition/access.js';
import { ApprovalFlowsError } from '../../errors.js';
` + part("export async function remove(", "  await ctx.options.lock(") + `  const { runs, submitted } = await readManagement(key);
  if (runs > 0 || submitted)
` + part("        throw new ApprovalFlowsError(\n          'HAS_DOCUMENTS',", "      const documents = tx.repository<") + `}
` + part("export async function deleteVersion(", "  await ctx.db().transaction(") + `  const db = await readManagement(key);
  const { flow, used } = db;
  const { id } = versionRow(db, key, no);
  if (used)
` + part("        throw new ApprovalFlowsError(\n          'HAS_DOCUMENTS',\n          'This version", "    await tx.repository(COLLECTIONS.versions).updateMany(") + `}
` + part("export async function versionDetail(", "  const db = ctx.db();") + `  const db = await readManagement(key);
  const version = versionRow(db, key, no);
  const [view] = await versionViews(ctx, db, db.flow, [version], new Map(Object.entries(db.counts)));
  const flow = db.definition;
  const env = flow ? referencedEnv(flow, db.env, ctx.usesScope) : {};
  const refs = await userRefs(db, envIds(env));
` + part("  return {\n    ...view,\n    latestTest:", "    files: version.files,") + `    dataAccess: mergeAccess(db.access.map(({method, ...access}) => ({...access, operations: operations.get(method) ?? dataOperations}))),
` + strings.Replace(part("    env: envView(env, refs),", "export async function activate("), "version.env", "db.env", 1) + `
` + part("export async function deliveries(", "  const db = ctx.db();") + `  const db = await readManagement(key);
  return listDeliveries(db, key, page, pageSize);
}
` + part("export async function versions(", "  const db = ctx.db();") + `  const db = await readManagement(key);
  const { flow, versions: rows, total } = db;
  return {
    data: await versionViews(ctx, db, flow, rows, new Map(Object.entries(db.counts))),
` + strings.Replace(part("    meta: {\n      total,\n      page,", "export async function version("), "(await settingsRow(db, key))", "db.settings", 1),err
	case "definitions/version-labels":
		return part("import { flattenMessages }", "function* walk(") + part("export function textOf(", "/** Every node's name"), err
	case "definitions/management/overview":
		_, body, ok := strings.Cut(text, "  if (!current || !version)")
		if !ok { return "", errors.New("missing approval overview mapper") }
		return `import { applicationTemplates } from '../../notifications/application-templates.js';
import { noticeEvents } from '../../../shared/notifications/templates.js';
import { parse, textOf } from '../version-labels.js';
import { readManagement, userRefs } from './shared.js';
import { deferRead } from 'nocobase-tsroutes:bridge';
import { scopeValues, userConditions } from '../../../shared/user-scope.js';
import { versionViews, selectedVersion } from './rows.js';
import { needsReview } from './settings.js';
import { ApprovalFlowsError } from '../../errors.js';
import { parseDocumentModel, modelFields } from '../../../shared/definition/model.js';
` + part("export async function list(", "  const db = ctx.db();") + `  const {items: flows, people} = await deferRead();
` + part("  const q = query.q?", "  for (const flow of flows)") + `  for (const db of flows) {
    db.people = people;
    const {flow} = db;
` + part("    const { overview, version } = await readOverview(", "export async function fields(") + `
` + part("export async function fields(", "  const db = ctx.db();") + `  const state = selectedVersion(await readManagement(key), key, no);
  const model = parseDocumentModel(JSON.stringify(state.model));
` + part("  return modelFields(model).map(", "export async function designerOptions(") + strings.Replace(part("export async function roles(", "  const db = ctx.db();"), "applicationTemplates(ctx.db(), noticeEvents)", "applicationTemplates(noticeEvents)", 1) + `  const db = await readManagement(key);
  return (await readOverview(ctx, db, db.flow, locale)).overview;
}
` + part("async function readOverview(", "  const settings = await settingsRow(db, key);") + `  const {versions, settings} = db;
  const counts = new Map(Object.entries(db.counts));
  const views = await versionViews(ctx, db, flow, versions, counts);
  const current = views.find(view => view.current);
  const version = db.labels && {files:db.labels, env:db.env};
  if (!current || !version)` + body, nil
	case "notifications/application-templates":
		return `import { deferRead } from 'nocobase-tsroutes:bridge';
` + part("function overrides(", "export async function applicationTemplates(") + `export async function applicationTemplates(events) {
  const rows = (await deferRead()).templates.filter(row => events.includes(row.event));
  ` + part("const templates: ApplicationNoticeTemplates", "export async function templateEdition("), err
	case "routes/index":
		return part("import approvalFlowsListDocuments ", "import approvalFlowsListRelationOptions ") + part("import approvalFlowsListDocumentEvents ", "import approvalFlowsGetDocument ") + part("import approvalFlowsListFlows ", "import approvalFlowsPreviewPath ") + part("import approvalFlowsListFields ", "import approvalFlowsEditVersionEnv ") + part("import approvalFlowsListDeliveries ", "import approvalFlowsEnableVersion ") + part("import approvalFlowsGetSettings ", "import approvalFlowsListInitiators ") + part("import approvalFlowsListTasks ", "import approvalFlowsApproveTask ") + part("import approvalFlowsListFunctions ", "import approvalFlowsPrecheckDocument ") + part("import approvalFlowsListInitiators ", "  approvalFlowsPrecheckDocument,") + "  approvalFlowsDeleteFlow, approvalFlowsDeleteVersion, approvalFlowsListDocuments, approvalFlowsListTasks, approvalFlowsListDocumentEvents, approvalFlowsCountTasks, approvalFlowsListTaskGroups, approvalFlowsListPeople,\n  approvalFlowsListFlows, approvalFlowsGetStartForm, approvalFlowsListFields, approvalFlowsListInitiators, approvalFlowsGetFlow, approvalFlowsGetSettings, approvalFlowsPatchSettings, approvalFlowsListDeliveries, approvalFlowsListVersions, approvalFlowsGetVersion,\n];\nexport default routes;", err
	case "route-kit":
		return `export { PARTICIPANTS, notFound, precondition } from './routes/center-support.js';
export { DocumentListQuery, DocumentSummarySchema, DocumentPageMeta, TaskPageMeta, CursorMeta, CursorQuery, DocumentParams, EventSchema, StartFormSchema, StartFormQuery, FlowCardSchema, FlowListQuery, KeyParams, UserRefSchema, PageMeta, DisplayLocaleQuery, PeopleQuery, centerSchemas, ApprovalFunctionSchema, TotalMeta } from './routes/schemas.js';
export { PatchSettingsBody, FlowListItemSchema, VersionParams, InitiatorsQuery, CollectionFieldSchema, VersionDetailSchema, PageQuery, DeliverySchema, OverviewSchema, SettingsSchema, VersionSchema, RoleOptionSchema, NoticeTemplatesSchema } from './routes/management-schemas.js';
export { ApprovalFlowsError } from './errors.js';
export { audited, holds, viewerOf, approvalRouter, requireAction, tags } from './routes/http.js';
export { jsonLimit, approvalRouteMiddleware, noStore } from './routes/middleware.js';
export { actorOf, flowTarget, versionTarget, precondition as managementPrecondition, requires, notFound as managementNotFound } from './routes/management-support.js';`, nil
	case "routes/management-support":
		return `import { requireAction, holds, viewerOf } from './http.js';
import { apiErrorResponse } from '@nocobase/app-server/router';
` + part("export const notFound:", "export const draftChanged:") + part("export const precondition =", "export const filePath ="), err
	case "routes/management-schemas":
		return `import {z} from 'zod';
import { APPROVAL_KEY_PATTERN } from '../../shared/names.js';
import { hookAccessSchema } from '../../shared/definition/access.js';
import { UserRefSchema } from './schemas.js';
` + part("const MAX_PAGE_SIZE =", "/** One file of a draft") + part("export const VersionParams:", "export const FileParams:") + part("export const PageQuery:", "export const DiffQuery:") + part("export const InitiatorsQuery:", "export const DeleteFileQuery:") + part("export const CollectionFieldSchema:", "export const SimulateBody:") + part("const scopes =", "const envPatch =") + part("const revision =", "const userIds =") + part("export const PatchSettingsBody:", "// --- Responses") + part("const people = z.array(UserRefSchema);", "export const ProblemSchema:") + part("const TestSummarySchema =", "const nodeAuthor =") + part("export const FlowListItemSchema:", "export const DesignerOptionsQuery:") + part("const environment =", "export const VersionEditorSchema:") + part("export const DeliverySchema:", "const reverted =") + part("export const SettingsSchema:", "export interface ImportResultView"), err
	case "routes/schemas":
		return `import {z} from 'zod';
import { APPROVAL_KEY_PATTERN } from '../../shared/names.js';
import { approvalExtensionsToken } from '../tokens.js';
import { FIELD_WIDGETS } from '../../shared/field-display.js';
import { DOCUMENT_SORTS, TASK_RESULTS } from '../../shared/views.js';
` + part("const MAX_PAGE_SIZE =", "export const comment:") + part("export const KeyParams:", "export const RelationOptionsQuery:") + part("export const DocumentParams:", "export const RetryExternalSyncParams:") + part("const json = z.record(", "export const FlowCardSchema:") + part("export const PageMeta:", "export const TotalMeta:") + part("const booleanQuery =", "const cursorFields =") + part("const int64Id =", "export const PreviewPathBody:") + part("export const FlowCardSchema:", "const completionFields =") + part("const cursorFields =", "export const PeopleQuery:") + part("export const openedRevision:", "export const DecideBody:") + part("const CopySchema =", "export const PageMeta:") + part("export const PeopleQuery:", "// --- Bodies") + part("export const TotalMeta:", "const extensionFields =") + part("export const ApprovalFunctionSchema:", "interface CenterSchemas") + part("const schemasByApp =", "  const nodeViewSchema =") + part("  const TaskListItemSchema =", "  const ActionResultSchema =") + part("  const CountsSchema =", "  const schemas: CenterSchemas =") + `  const schemas = { PersonSchema, CountsSchema, TaskGroupsSchema, TaskListQuery, TaskListItemSchema };
  schemasByApp.set(app, schemas);
  return schemas;
}`, err
	case "routes/middleware":
		return `import { approvalGuard } from 'nocobase-tsroutes:bridge';
` + strings.Replace(text, "    auth,\n    authz,", "    auth: approvalGuard(auth, personOnly),\n    authz,", 1), err
	case "routes/http":
		return `import { ApiError, apiErrorHandler } from '@nocobase/app-server/router';
import { describeAudit } from 'nocobase-tsroutes:bridge';
import notificationsEnUS from '../../shared/locales/notifications.en-US.js';
import { getRequestLocale, getRequestTranslator } from '@nocobase/i18n/server';
import { i18nToken } from '@nocobase/app-server/i18n';
import { Hono } from 'hono';
import { PACKAGE_NAME } from '../../shared/names.js';
import { businessResource } from '../../shared/access.js';
import { ApprovalFlowsError } from '../errors.js';
import { APPROVAL_TIME_ZONE_HEADER } from '../../shared/definition/field-model.js';
` + part("export const DOMAIN =", "/**\n * Whether a person signed in themselves") + part("export async function viewerOf(", "const AUDIT_TARGETS =") + part("function auditOperation(", "\n}") + "\n}", err
	}
	return "", nil
}
