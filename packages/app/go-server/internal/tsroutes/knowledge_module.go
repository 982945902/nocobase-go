package tsroutes

import (
	"errors"
	"path/filepath"
	"strings"
)

func knowledgeSource(directory, path, text string) (string, error) {
	name, err := filepath.Rel(directory, path)
	if err != nil {
		return "", err
	}
	name = strings.TrimSuffix(filepath.ToSlash(name), filepath.Ext(name))
	invalid := false
	part := func(from, to string) string {
		_, tail, ok := strings.Cut(text, from)
		if !ok {
			invalid = true
			return ""
		}
		if to == "" {
			return from + tail
		}
		section, _, ok := strings.Cut(tail, to)
		if !ok {
			invalid = true
		}
		return from + section
	}
	var module string
	switch name {
	case "index":
		module = part("export { default }", "export * from './indexing/index.js';")
	case "providers/indexing":
		module = part("import {\n  createServiceToken,", "import { createKnowledgeIndexing }") + `import { createKnowledgeIndexing } from 'nocobase-tsroutes:knowledge';
` + part("const runtimeToken =", "const SCOPE =") + part("export function indexingProvider(", "    private onError =") + part("    public override register()", "      container.singleton(knowledgeIndexingExtensionsToken") + `      if (this.app.config.get('knowledge')?.indexingEnabled === false) return;
` + part("      container.singleton(knowledgeIndexingExtensionsToken", "          database: container.resolve(") + part("          knowledge: container.resolve(", "          embedding: () =>") + part("        }),\n      );\n      container.singleton(\n        knowledgeIndexingToken", "      const registry = this.app.container.resolve(") + `      if (!this.app.container.has(runtimeToken)) return;
` + part("      const registry = this.app.container.resolve(", "      try {") + `      if (!this.app.container.has(runtimeToken)) return;
` + part("        this.runtime = this.app.container.resolve(runtimeToken);", "      } catch (error)") + "    }\n" + part("    public override async shutdown()", "")
	case "extension/pgvector/index", "extension/sqlite-vec/index":
		settings := "parsePgSettings"
		if name == "extension/sqlite-vec/index" {
			settings = "parseSqliteSettings"
		}
		module = "import { " + settings + " } from './config.js';\n" + `import { z } from 'zod';
import {parseWith} from '../sqlite-vec/config.js';
` + part("export const ", "  parseConfig:") + `  parseConfig: value => parseWith(z.object({resourceHash: z.string().regex(/^[0-9a-f]{64}$/)}).strict(), value),
  resourceIdentity: config => config.resourceHash,
` + part("  parseSettings:", "  resourceIdentity:") + "};"
	case "extension/pgvector/config":
		module = part("import { z }", "import { canonicalJson,") + part("import { embeddingSchema", "export interface PgIndexingConfig") + part("export function parsePgSettings(", "export function pgResourceIdentity(")
	case "services/context":
		module = part("export function createKnowledgeContext(", "  let parse:") + "  return { announce: publish,\n" + part("    events: {\n      on(listener)", "")
	case "online-agent/integration":
		module = part("export async function knowledgeOnlineAgent(", "    credentialType: entry.ONLINE_AGENT_CREDENTIAL,") + "  };\n}"
	case "providers/knowledge":
		module = `import { ServiceProvider } from '@nocobase/service-provider';
import { realtimeServiceToken } from '@nocobase/app-server/realtime';
import { KNOWLEDGE_TOPIC } from '../../shared/knowledge.js';
import { serverFileRepositoryManagerToken, usageManager } from 'nocobase-tsroutes:knowledge';
import { knowledgeToken } from '../tokens.js';
import { createKnowledge } from '../services/knowledge.js';
` + part("const MINUTE =", "  private onError =") + `  private onError = (message: string) => console.error(message);
` + part("  public override register()", "    const maxFileSize =") + `    container.instance(serverFileRepositoryManagerToken, usageManager);
` + part("    this.app.container.singleton(knowledgeToken,", "        database: resolver.resolve(") + `
        realtime: config().realtime,
        files: {maxBytes: config().maxFileSize},
` + part("        proposals: config().proposals", "        // Resolved on each question") + part("        basePath: () =>", "        files: {") + "      }),\n    );\n  }\n" + strings.Replace(part("  public override async start()", ""), "if (this.release ||", "if (!this.app.config.get('knowledge')?.realtime || this.release ||", 1)

	case "services/knowledge":
		module = `import { readContext, permissions, withSearch, chunkingForRequests, resumeFiles, sweepUploads } from 'nocobase-tsroutes:knowledge';
import {fileStore as store} from 'nocobase-tsroutes:knowledge';
import {createFileService, finishExtraction} from './files.js';
import { createContainsSearch } from './search.js';
import { createChunkingService } from './tuning.js';
import { createDocumentService } from './documents.js';
import { createIndexingService } from './indexing.js';
import { fileUrls } from './file-info.js';
import { createProposalService } from './proposals.js';
` + part("export function createKnowledge(", "  const context:") + `  const context = readContext({urls:fileUrls(deps.basePath), realtime:deps.realtime});
  const docs = withSearch(createDocumentService(context), createDocumentService, createContainsSearch);
` + part("  let indexer:", "  const docs =") + `
  const files = {...createFileService(context, docs, {store, maxBytes: deps.files?.maxBytes}), resume: resumeFiles};
  return { cleanup: sweepUploads, events: context.events, docs, files, permissions, chunking: chunkingForRequests(createChunkingService, finishExtraction),
` + part("    proposals: createProposalService(", "    permissions: createPermissionService(") + part("    indexing: createIndexingService(", "    registerSubjectProvider:") + "  };\n}"
	case "services/doc-permissions":
		module = part("import {\n  KNOWLEDGE_GRANT_LEVELS,", "  const accessFor =") + "  const accessFor = () => context.accessCheck;\n" + part("  async function entriesOf(", "")
	case "services/writes":
		module = strings.Replace(text, "tx.afterCommit(() => context.parse(id))", "tx.deferParse(id)", 1)
	case "routes/docs/replace-doc-permissions":
		// Inline guards run before validators in the embedded router.
		module = part("import {", "    apiValidator('param', DocParams),") + strings.Replace(part("    async (c, next) => {", "    apiValidator('json', PermissionsBody),"), "c.req.valid('param').docId", "c.req.param('docId')", 1) + part("    apiValidator('param', DocParams),", "    async (c, next) => {") + part("    apiValidator('json', PermissionsBody),", "")
	case "services/files":
		module = `import {isParsed} from '@nocobase/document-extractor/formats';
import {createAccessCheck} from 'nocobase-tsroutes:knowledge';
import {KNOWLEDGE_EXTRACT_MAX, KNOWLEDGE_FILE_SIZE_MAX} from '../../shared/knowledge.js';
import {conflict, docNotFound, invalid, KnowledgeError, notFound} from '../errors.js';
import {readableDoc, requireAddUnder, spaceOfDoc} from './documents.js';
import {fileInfo} from './file-info.js';
import {versionsRepo, findSpaceById, num, findDoc, findDocBySlug, findVersion, findFile} from './store.js';
import {writeChunks, appendVersion, checkParent, ensureSpace, freeSlug, insertDoc, nextSortOrder} from './writes.js';
import * as check from './validate.js';
` + part("export function createFileService(", "  const store =") + "  const store = deps.store;\n" + part("  const versionFile =", "    async idle(") + "  };\n  return service;\n}\n" + part("export async function storeFile(", "  const sha256 = createHash(") + "  const {id, sha256} = await store.store(file, uploader);\n" + part("  const record = await findFile(context.read(), id);", "/** Deletes a stored file's row") + "export async function discardFile(context, store, id) { await store.remove(id); }\n" + part("export function proposedVersionFile(", "")
		module = strings.Replace(module, "(await access.doc(found)).space", "(await spaceOfDoc(context, found)).ref", 1)
		module = strings.Replace(module, "tx.afterCommit(() => context.parse(version.id))", "tx.deferParse(version.id)", 1)
		module += strings.Replace(part("  async function finish(", "  async function parse("), "  async function finish(", "export async function finishExtraction(context,", 1)
	case "services/proposals":
		module = `import {createAccessCheck, proposalContext, ticketUpload} from 'nocobase-tsroutes:knowledge';
import {conflict, forbidden, docArgumentNotFound, invalid, KnowledgeError, notFound} from '../errors.js';
import {KNOWLEDGE_PROPOSALS_PER_RUN} from '../../shared/knowledge.js';
import {spaceOfDoc} from './documents.js';
import {checkParent, ensureSpace, hashOf} from './writes.js';
import {appendVersion, freeSlug, insertDoc, nextSortOrder} from './writes.js';
import {proposedVersionFile, storeFile, discardFile} from './files.js';
import {json, findDocBySlug, versionsRepo} from './store.js';
import * as check from './validate.js';
import {fileInfo} from './file-info.js';
import {docsRepo, filesOf, findDoc, findFile, findSpace, findSpaceById, findVersion, isoOrNull, iso, num, proposalsRepo, spacesRepo} from './store.js';
import {authorOf, namesFor, sourceOf} from './views.js';
` + part("async function proposalDoc(", "export function createProposalService(") + `
export function createProposalService(context, files) {
  function call(method, viewer, ...args) {
    const scoped = proposalContext(context, viewer, method === 'listPage' ? args[0].space : undefined);
    return forReader(scoped.context, files)[method](scoped.viewer, ...args);
  }
  async function redeem(ticketId, token, file) {
    const {ticket} = ticketUpload();
    const valid = ticket != null;
` + part("      if (!valid)", "      const taken = await ticketsRepo(") + part("      const reader: KnowledgeReader =", "      const named = filename") + `    const named = filename ? new File([], filename, {type: file.type}) : file;
    if (filename) Object.defineProperty(named, 'size', {value: file.size});
    return call('proposeFile', reader, input, named);
  }
  return {redeem, enabled: () => files.enabled(), file: (...args) => call('file', ...args), accept: (...args) => call('accept', ...args), reject: (...args) => call('reject', ...args), withdraw: (...args) => call('withdraw', ...args), proposeFile: (...args) => call('proposeFile', ...args), propose: (...args) => call('propose', ...args), get: (...args) => call('get', ...args), listPage: (...args) => call('listPage', ...args)};
}
function forReader(context, files) {

` + part("  const resolverFor =", "  const store =") + "  const store = files.store;\n" + strings.ReplaceAll(part("  const uploaderOf =", "    async ticket(viewer,"), "tx.afterCommit(() => discardFile(context, store(), fileId))", "tx.discardFile(fileId)") + part("    async file(viewer, id)", "type Filter =")

	case "services/tuning":
		module = strings.Replace(part("import {\n  chunkingOf,", "  const queued ="), "from './access.js'", "from 'nocobase-tsroutes:knowledge'", 1) + part("  async function mark(", "  async function run(") + part("  async function schedule(", "    if (running === spaceId)") + "  }\n" + part("  async function config(", "    async defaultChanged()") + "    rechunkDoc,\n  };\n}"
	case "services/documents":
		module = `import { revisionViewer, createAccessCheck, countsOf, readableAncestors, treeContext } from 'nocobase-tsroutes:knowledge';
import { conflict, invalid, docNotFound, notFound } from '../errors.js';
import { appendVersion, ensureSpace, freeSlug, insertDoc, checkParent, nextSortOrder, refreshAclKeys } from './writes.js';
import { docsRepo, findDocBySlug } from './store.js';
import { allSpaceRefs, spacesOf, json } from './store.js';
import { passes } from './permissions.js';
import { recallOf } from './tuning.js';
import { chunksById, excerptOf, fusedMax, fuseRankings, isCurrent, isoTime, liveDocs, termsOf, titleHolds, providerRanks, rerank, RRF_K } from './search.js';
import * as check from './validate.js';
import { accessOf as accessOfLevel } from '../../shared/knowledge.js';
import { readableDocs } from './readable.js';
import { chainOf } from './access.js';
import { spaceKey } from './store.js';
import { docSummary, docView, namesFor, versionView } from './views.js';
import { fileInfo, versionFileInfo } from './file-info.js';
import { findDoc, findSpaceById, findVersion, versionsRepo, num, filesOf } from './store.js';
` + part("function emitChunks(", "/** The ancestors of") + part("export function createDocumentService(", "    const children = (") + "    const { children, pending, entries } = countsOf(doc.id);\n" + part("    const names = await namesFor(context.access, [", "  const service: DocumentService =") + "  const service = {\n" + part("    async tree(viewer,", "      const access = resolverFor(viewer);") + "      const {context,access,records,treeDocs,entries,pending,files}=treeContext(viewer,ref);\n      await access.requireRead(ref);\n      const chain = chainOf(context.access,ref);\n" + part("      const spaces: KnowledgeTree", "              await docsOf(conn, [record.id],") + "              treeDocs.get(record.id),\n" + part("              acl.gates,", "      const pending = await pendingCounts(") + part("      const children = new Map<string, number>();", "      const files = await currentFiles(conn, context.urls, all);") + part("      for (const [index, entry] of listed.entries())", "    get: (viewer, docId)") + part("    get: (viewer, docId)", "    async resolve(viewer,") + part("    async versions(viewer,", "    async create(viewer,") + "    async create(viewer, raw) {\n      viewer = revisionViewer(viewer);\n" + part("      const input = check.body(raw) as Partial<CreateKnowledgeDocRequest>;", "    async update(viewer,") + "    async update(viewer, docId, raw) {\n      viewer = revisionViewer(viewer);\n" + part("      const input = check.body(raw) as Partial<UpdateKnowledgeDocRequest>;", "")
	case "services/indexing":
		module = `import {createAccessCheck, indexContext} from 'nocobase-tsroutes:knowledge';
import {docNotFound} from '../errors.js';
` + part("import { readableDoc }", "    notifications() {") + "    notifications() { return indexer() && context.realtime ? 'partial' : 'none'; },\n" + part("    async doc(viewer,", "    async unfinished(viewer,") + "    async unfinished(viewer, space) {\n      const {context,access} = indexContext(viewer,space);\n" + part("      await access.requireRead(space);", "")

	case "route-kit":
		module = `import {authenticationToken} from '@nocobase/app-plugin-authentication';
import {actionAccess} from '@nocobase/authorization/core/access';
import {spaceOf, uploadForm, ticketUpload} from 'nocobase-tsroutes:knowledge';
export async function bodyFile(context, maxBytes, name) {
  const {size} = ticketUpload();
  if (size > maxBytes) throw fileTooLarge(maxBytes);
  const file = new File([], name);
  Object.defineProperty(file, 'size', {value: size});
  return file;
}
import {invalid} from './errors.js';
import {ApiError,apiErrorResponse,parseApiInput} from '@nocobase/app-server/router';
import {bodyLimit} from 'hono/body-limit';
import {fileTooLarge, knowledgeErrorHandler, unsupportedContentType} from './route-errors.js';
import {knowledgeToken} from './tokens.js';
import * as check from './services/validate.js';
` + strings.Replace(part("export const OWNER_FLAG =", "/** One page of a list"), "context.req.parseBody()", "uploadForm()", 1) + part("export function proposalOfForm(", "/** The request body as one file") + part("export const spaceNotFound:","/** The inputs of a knowledge endpoint") + part("export async function knowledgeRouteContext(", "  type KeyEnv =") + part("  const knowledge = container.resolve(", "  const integration =") + "  const authenticate = authentication.required();\n" + part("  const context: KnowledgeRouteContext =", "      const keyAccess =") + `      return { userId: auth.user.id };
    },
  };
  return {context: {...context, spaceOf}, authenticate};
}
export { knowledgeToken, knowledgeIndexingToken } from './tokens.js';
export * from './route-schemas.js';
export * from './route-openapi.js';
export { knowledgeErrorHandler } from './route-errors.js';`
		module += "\n" + part("export const requireIndexingAccess =", "/** The schemas of the Knowledge API.")

	case "indexing/runtime":
		module = `import {actionAccess} from '@nocobase/authorization/core/access';
import {z} from 'zod';
import {conflict, invalid} from '../errors.js';
import {canonicalJson, nextRevision, revisionOf, sha256} from './vector.js';
import {settingsRepo, generationsRepo, workRepo, configOf, requestsRepo, receiptOf, EMPTY_TARGET, targetOf} from './store.js';
` + part("const requestSchema =", "const requestHash =") + part("const requireAction =", "/** Spaces per query") + part("const cleanupAt =", "/** All authoritative state") + `
export function attachIndexer(deps, handlers) {
` + part("  const indexListeners =", "  async function plan(") + `  return deps.knowledge.registerIndexer({
` + part("        notifications: 'partial',", "        async states(sections)") + `    ...handlers,
    async reindex(docId) {
      await handlers.reindex(docId);
      notify(docId);
    },
  });
}
export function management(deps) {
  const {ready, instances, tx} = deps;
  const now = () => deps.stamp ?? new Date().toISOString();
  const requestHash = value => deps.hash(canonicalJson(z.json().parse(value)));
  const configDigest = value => sha256(canonicalJson(value));
` + strings.Replace(part("  async function plan(", "    let backend = backends.get(config.key);"), "const configHash = requestHash(", "const configHash = configDigest(", 1) + "  }\n" + part("  async function connection(", "    return { backend: storageConnection(") + "    storageConnection(generation);\n  }\n" + part("  async function current(", "  async function tryPublish(") + part("  async function replay(", "    // Never turn a committed admission") + `
    if (receipt.changed && receipt.enabled && receipt.generationId) deps.dispatch(receipt.generationId);
    return receipt;
  }

` + part("  async function generationStatus(", "    const raw = await conn.query") + "    const raw = row.groups;\n" + part("    const count = z.coerce.number()", "        await reconcile().catch(") + "        deps.dispatch(receipt.generationId);\n        return receipt;\n      },\n" + part("      async instances(context)", "        let dependencyReason:") + "        const dependencyReason = deps.dependencyReason ?? null;\n" + part("        return {\n          revision: revisionOf(row.revision),\n          enabled,", "    async start()") + "  };\n}"
	}
	if invalid {
		return "", errors.New("unexpected Knowledge source: " + name)
	}
	return module, nil
}
