import {installKnowledgeAdmin, installRechunk, suspendKnowledge} from 'nocobase-tsroutes:bridge';
import {attachIndexer, management} from './indexing/runtime.js';
import {parseIndexingInstances} from './indexing/config.js';
import {createKnowledgeContext} from './services/context.js';
import {invalid} from './errors.js';
import {createServiceToken} from '@nocobase/service-provider';

const lifecycle = {resumed: []};
installKnowledgeAdmin(lifecycle);
lifecycle.configurator = Object.freeze({
  registerOnlineAgentGlobalScope(scope) {
    const template = scope.systemPromptTemplate?.template;
    if (lifecycle.prompt || typeof template !== 'function' || Object.keys(scope).length !== 1) {
      throw new Error('Invalid Knowledge global scope');
    }
    lifecycle.prompt = strategy => template({
      systemPrompt: '', variable: strategy === undefined ? undefined : {knowledgeRetrieval: strategy},
    });
  },
});
export const serverFileRepositoryManagerToken = createServiceToken('knowledge.fileUsages');
export const usageManager = {
  registerUsage(usage) {
    if (lifecycle.usage) throw new Error('Duplicate knowledge file usage');
    lifecycle.usage = usage;
  },
};
export function resumeFiles() { lifecycle.resumed.push('files'); }
export async function sweepUploads({graceMs}) { read('sweep', {graceMs}); }
import {createPermissionService} from './services/doc-permissions.js';
import {createSubjects} from './services/subjects.js';
import {space as validateSpace} from './services/validate.js';
import {spaceKey} from './services/store.js';
import {createAccessCheck as evaluateAccess} from './services/access.js';

function read(method, payload = {}) {
  const response = __nocobaseHost('knowledge.' + method, payload);
  if (Object.hasOwn(response, 'error')) throw new Error('Knowledge read failed');
  return response.value;
}

const sort = { field: name => ({ asc: () => name, desc: () => '-' + name }) };
const select = { fields: (...keys) => keys };
const repositories = {
  kbDocs: {findOne: ({filter}) => read('doc', filter)},
  kbSpaces: {findOne: ({filter}) => read('space', filter)},
  kbDocVersions: {
    findOne: ({filter}) => read('version', {id: filter.docId, version: filter.version}),
    count: ({filter}) => read('count', {id: filter.docId}),
    findMany(input) {
      if (input.sort(sort) !== '-version') throw new Error('Unsupported history order');
      return read('history', {id: input.filter.docId, columns: input.select(select), offset: input.offset, limit: input.limit});
    },
  },
  kbFiles: {
    findOne: ({filter}) => read('files', {ids: [filter.id]})[0],
    findMany({filter}) {
      const ids = filter({or: rows => rows, string(field) {
        if (field !== 'id') throw new Error('Unsupported file lookup');
        return {eq: id => id};
      }});
      return read('files', {ids});
    },
  },
  kbChunks: {
    findMany(input) {
      if (input.sort(sort) !== 'ordinal') throw new Error('Unsupported chunk order');
      return read('chunks', {id: input.filter.docId, version: input.filter.version});
    },
  },
};
const connection = { repository(name) {
  if (!Object.hasOwn(repositories, name)) throw new Error('No such Knowledge repository');
  return repositories[name];
}};
export const countsOf = id => read('counts', {id});
export const readableAncestors = (access, connection, doc) => read('breadcrumbs', {id: doc.id});
export function revisionViewer(viewer) {
  const actor = read('revisionActor');
  return actor ? {...viewer, actor} : viewer;
}
function matchingSiblings(nodes, filter) {
  const match = filter({
    and: tests => row => tests.every(test => test(row)),
    string(field) {
      if (field !== 'parentId' && field !== 'spaceId') throw new Error('Invalid sibling filter');
      return {eq: id => row => row[field] === id, empty: () => row => row[field] == null};
    },
  });
  return nodes.filter(match);
}
async function revisionTransaction(run, {doc, current, space, defaultChunking, ref, nodes, prior, approval, file, extraction}) {
  const plan = {id: doc?.id, values: {}, chunks: []};
  const tables = {
    kbDocs: {
      findOne({filter}) {
        if (ref && 'slug' in filter) return read(approval ? 'approvalSlug' : 'slugTaken', filter) ? {slug: filter.slug} : null;
        if (ref && filter.id !== doc?.id) return nodes.find(row => row.id === filter.id) ?? null;
        if (!doc && approval) return null;
        if (filter.id !== doc.id) throw new Error('Invalid revision document');
        return doc;
      },
      findMany({filter}) { return matchingSiblings(nodes, filter); },
      createOne({values}) {
        if (!ref || doc || values.spaceId !== space.id) throw new Error('Invalid new document');
        doc = plan.values = values;
        plan.id = doc.id;
      },
      updateMany({filter, values}) {
        if (typeof filter === 'function') {
          const compare = field => ({eq: value => doc[field] === value});
          if (!filter({and: tests => tests.every(Boolean), string: compare, number: compare})) return {updatedCount: 0};
        } else if (filter.id !== doc.id || (!approval && doc.kind !== 'folder')) throw new Error('Invalid revision update');
        plan.values = values;
        return {updatedCount: 1};
      },
    },
    kbDocVersions: {
      findOne({filter}) {
        if (extraction && filter.id === current.id) return current;
        if (filter.docId !== doc.id || filter.version !== Number(doc.currentVersion)) throw new Error('Invalid revision base');
        return current;
      },
      updateMany({filter, values}) {
        if (!extraction || filter.id !== current.id || plan.values.parseStatus) throw new Error('Invalid extraction result');
        plan.values = values;
      },
      createOne({values}) {
        if (plan.version) throw new Error('Duplicate revision');
        plan.version = values;
      },
    },
    kbSpaces: {
      findOne({filter}) {
        if (ref && filter.scope === ref.scope && filter.scopeId === ref.scopeId) return space;
        if (filter.id !== space?.id) throw new Error('Invalid chunk settings');
        return space;
      },
      createOne({values}) {
        if (!ref || space) throw new Error('Invalid new space');
        space = read('createSpace', values);
      },
    },
    kbChunks: {
      findMany({filter, sort: order}) {
        if (!prior || filter.docId !== doc.id || order(sort) !== 'ordinal') throw new Error('Invalid prior sections');
        return prior;
      },
      deleteMany({filter}) {
        if (filter.docId !== doc.id || plan.replaced) throw new Error('Invalid chunk removal');
        plan.replaced = true;
      },
      createOne({values}) {
        if (!plan.replaced) throw new Error('Invalid chunk insert');
        plan.chunks.push(values);
      },
    },
  };
  const tx = {conn: {repository: name => tables[name]}, defaultChunking,
    deferParse: id => read('revisionParse', {id}),
    emit(event) {
      if (event.docId !== doc.id || (event.version != null && event.version !== (prior || extraction ? doc.currentVersion : plan.values.currentVersion))) throw new Error('Invalid revision event');
      if (event.type === 'doc.changed') plan.changed = true;
      else if (event.type === 'doc.versioned') plan.versioned = true;
      else if (event.type === 'chunks.changed' && event.spaceId === doc.spaceId) plan.indexed = true;
      else throw new Error('Unexpected revision event');
    },
  };
  if (approval) {
    tables.kbFiles = {findOne: ({filter}) => filter.id === file?.id ? file : null};
    return {tables, tx, plan};
  }
  const result = await run(tx);
  if (prior || extraction) return plan;
  read(ref ? 'finishCreate' : 'finishRevision', plan);
  return result;
}
async function documentTransaction(run) {
  const snapshot = read('beginDocMutation');
  if (snapshot.reparse) {
    const plan = {};
    const versions = {
      findOne({filter}) {
        if (filter.docId !== snapshot.docId || filter.version !== snapshot.number) throw new Error('Unexpected retry version');
        return snapshot.version;
      },
      updateMany({filter, values}) {
        if (plan.id || filter.id !== snapshot.version.id) throw new Error('Unexpected parse target');
        plan.id = filter.id;
        plan.values = values;
      },
    };
    await run({
      conn: {repository: name => name === 'kbDocVersions' ? versions : undefined},
      deferParse(id) { plan.deferred = id; },
      emit(event) {
        if (event.type !== 'doc.changed') throw new Error('Invalid parse event');
        plan.docId = event.docId;
      },
    });
    read('retryParse', plan);
    return;
  }
  if (snapshot.revision) return revisionTransaction(run, snapshot);
  const {doc, parent, children, nodes, owners} = snapshot;
  const byId = nodes && new Map(nodes.map(node => [node.id, node]));
  const childrenOf = new Map();
  if (nodes) for (const node of nodes) {
    if (!childrenOf.has(node.parentId)) childrenOf.set(node.parentId, []);
    childrenOf.get(node.parentId).push(node);
  }
  const changes = {id: doc.id, values: {}, keys: Object.create(null)};
  const chunks = new Map(), events = new Set();
  const tables = {
    kbDocs: {
      findOne({filter}) {
        if (filter.id === doc.id) return doc;
        if (byId) return byId.get(filter.id) ?? null;
        if (filter.id === doc.parentId) return parent ?? null;
        throw new Error('Invalid document lookup');
      },
      findMany({filter, limit}) {
        if (typeof filter === 'function' && limit === 1) return children ? [true] : [];
        if (byId && typeof filter === 'function') return matchingSiblings(nodes, filter);
        if (byId && 'parentId' in filter) return childrenOf.get(filter.parentId) ?? [];
        if (filter.spaceId === doc.spaceId && nodes) return nodes;
        throw new Error('Invalid document traversal');
      },
      updateMany({filter, values}) {
        if ('aclKey' in values) changes.keys[filter.id] = values.aclKey;
        else {
          if (filter.id !== doc.id) throw new Error('Invalid document change');
          changes.values = values;
          if (nodes) Object.assign(byId.get(doc.id), values);
        }
      },
    },
    kbDocAccess: {findMany({filter}) {
      if (filter.spaceId !== doc.spaceId || !owners) throw new Error('Invalid grant space');
      return owners;
    }},
    kbChunks: {updateMany({filter, values}) { chunks.set(filter.docId, values.aclKey); }},
  };
  await run({conn: {repository: table => tables[table]}, emit(event) {
    events.add(event.type + ':' + event.docId);
  }});
  changes.changed = events.has('doc.changed:' + doc.id);
  changes.chunks = events.has('chunks.changed:' + doc.id);
  for (const [id, key] of Object.entries(changes.keys)) {
    if (chunks.get(id) !== key || (byId.get(id).kind !== 'folder' && !events.has('chunks.changed:' + id))) throw new Error('Incomplete index change');
  }
  read('finishDocMutation', changes);
}
export function ticketUpload() {
  return read('ticketFile');
}

export function uploadForm() {
  const {invalid, fields, name, type, size} = read('uploadForm');
  if (invalid) throw new TypeError('Invalid multipart data');
  const body = Object.assign(Object.create(null), fields);
  if (name) {
    const file = new File([], name, {type});
    Object.defineProperty(file, 'size', {value: size});
    body.file = file;
  }
  return body;
}
const storage = {
  store: (file, uploader) => read('attachUpload', {name: file.name, size: file.size, uploader}),
  remove: fileId => read('discardUpload', {fileId}),
  stream: file => Uint8Array.from(file.id, ch => ch.charCodeAt(0)),
};
export const fileStore = () => storage;

export function readContext(deps) {
  const {events, announce: publish} = createKnowledgeContext(deps);
  function announce(event) {
    if (event.type === 'index.changed') return read('indexChanged', {id: event.docId});
    else if (event.type !== 'indexer.changed') throw new Error('Unsupported index change');
    publish(event);
  }
  return {events, announce, newId: () => read('revisionID'), transaction: documentTransaction, now: () => new Date(read('mutationTime')), realtime: deps.realtime, read: () => connection, access: {space: ref => read('createRef', ref), names: () => new Map(Object.entries(read('names') ?? {}))}, urls: deps.urls};
}
export function createAccessCheck(context, reader) {
  if (context.searchAccess) return context.searchAccess;
  let destination;
  function accessForMove() {
    if (!destination) {
      const snapshot = read('moveAccess');
      const ref = snapshot.chain[0].ref;
      snapshots.set(ref, snapshot);
      destination = treeContext(reader, ref).access;
    }
    return destination;
  }
  return {
    reader,
    requireRead: space => accessForMove().requireRead(space),
    doc: doc => accessForMove().doc(doc),
    requireUnder: (space, parent, need) => accessForMove().requireUnder(space, parent, need),
    requireDoc(doc, need) {
      const rights = read('access', {id:doc.id});
      if ((need !== 'read' && need !== 'edit') || !rights[need]) throw new Error('Invalid document access');
      return rights;
    },
  };
}

const snapshots = new WeakMap();
export function spaceOf(raw) {
  return validateSpace(raw, requested => {
    const snapshot = read('tree', requested);
    if (!snapshot) return null;
    const ref = snapshot.chain[0].ref;
    snapshots.set(ref, snapshot);
    return ref;
  });
}
export function treeContext(viewer, ref) {
  const {chain, names, actor, key} = snapshots.get(ref);
  snapshots.delete(ref);
  const spaces = new Map(), docs = new Map(), grants = new Map(), parties = new Map();
  const entries = new Map(), pending = new Map(), files = new Map();
  const bySpace = new Map(chain.map(item => [spaceKey(item.ref), item]));
  for (const item of chain) {
    if (!item.space) continue;
    const id = item.space.id;
    spaces.set(spaceKey(item.ref), item.space);
    docs.set(id, item.docs);
    grants.set(id, item.entries);
    parties.set(spaceKey(item.ref), item.parties.map(keys => new Set(keys ?? [])));
    for (const entry of item.entries) entries.set(entry.docId, 1 + (entries.get(entry.docId) || 0));
    for (const doc of item.docs) {
      if (doc.pending) pending.set(doc.id, doc.pending);
      if (doc.file) files.set(doc.id, doc.file);
    }
  }
  const itemOf = space => bySpace.get(spaceKey(space));
  const context = {
    access: {
      inherits: () => chain.slice(1).map(item => item.ref),
      title: space => itemOf(space).title ?? null,
      names: () => new Map(Object.entries(names)),
    },
    read: () => connection,
  };
  const answers = {
    access: space => itemOf(space).access,
    related: async (space, action) => {
      const level = itemOf(space).ceiling;
      return level === 'manage' || (action === 'edit' && level === 'edit');
    },
  };
  const reader = {...viewer};
  if (key) reader.keyAccess = {action: key, related: false};
  if (actor) reader.actor = {...actor, granted: [{action: 'manage', related: true}, {action: 'edit', related: true}]};
  const access = evaluateAccess(context, reader, {answers, spaces, docs, entries: grants, parties});
  return {context, access, records: spaces, treeDocs: docs, grants, entries, pending, files};
}

export function proposalContext(context, viewer, ref) {
  const key = ref ?? {};
  if (!ref) snapshots.set(key, read('proposalScope'));
  const snapshot = snapshots.get(key);
  const {context: scoped, access, records, treeDocs} = treeContext(viewer, key);
  const spaces = new Map([...records.values()].map(item => [item.id, item]));
  const docs = new Map();
  for (const rows of treeDocs.values()) for (const row of rows) docs.set(row.id, row);
  const idsOf = filter => filter({or: keys => keys, string(field) {
    if (field !== 'id') throw new Error('Invalid proposal lookup');
    return {eq: id => id};
  }});
  let names = new Map();
  function load(ids) {
    const data = read('proposalRecords', {ids});
    for (const [id, detail] of Object.entries(data.docs)) {
      if (!docs.has(id)) docs.set(id, {id, spaceId: data.rows.find(row => row.docId === id).spaceId});
      Object.assign(docs.get(id), detail);
    }
    names = new Map(Object.entries(data.names));
    return data.rows;
  }
  if (snapshot.target) Object.assign(docs.get(snapshot.target.id), snapshot.target);
  function matchingProposals(input) {
    if (typeof input.filter !== 'function') return read('proposalConflicts', input.filter);
    const fields = {};
    const string = field => ({
      eq(value) { fields[field] = value; },
      empty() { fields[field] = null; },
    });
    input.filter({and: terms => terms, string});
    return read('proposalConflicts', fields);
  }
  const tables = {
    kbSpaces: {
      createOne({values}) {
        const space = read('proposalSpace', values);
        spaces.set(space.id, space);
        records.set(spaceKey(space), space);
      },
      findOne: ({filter}) => 'id' in filter ? spaces.get(filter.id) : records.get(spaceKey(filter)),
      findMany: ({filter}) => idsOf(filter).map(id => spaces.get(id)).filter(Boolean),
    },
    kbDocs: {
      findOne: ({filter}) => 'slug' in filter ? (read('proposalSlug', filter) ? {slug: filter.slug} : null) : docs.get(filter.id),
      findMany: ({filter}) => idsOf(filter).map(id => docs.get(id)).filter(Boolean),
    },
    kbProposals: {
      createOne: ({values}) => read('submitProposal', values),
      findOne: ({filter}) => load([filter.id])[0],
      findMany(input) {
        if (input.filter?.fileId) return read('uploadedProposals', input.filter);
        if (snapshot.stamp) return matchingProposals(input);
        if (input.sort(sort).join() !== '-createdAt,-id') throw new Error('Invalid proposal order');
        if (typeof input.filter === 'function') return load(idsOf(input.filter));
        return read('proposalHeaders', {...input.filter, limit: input.limit, cursor: input.cursor?.id});
      },
    },
    kbDocVersions: {
      findOne: ({filter}) => read('proposalVersion', filter),
      findMany: ({filter}) => read('uploadedVersions', filter),
    },
    kbFiles: repositories.kbFiles,
  };
  scoped.read = () => ({repository: name => tables[name]});
  const local = {
    ...context, read: scoped.read,
    access: {...scoped.access, names: () => names,
      space: requested => snapshot.chain.find(item => spaceKey(item.ref) === spaceKey(requested))?.ref ?? null},
    searchAccess: access,
  };
  if (snapshot.decision) {
    local.newId = () => read('revisionID');
    local.now = () => new Date(snapshot.stamp);
    local.transaction = async run => {
      const input = snapshot.decision === 'accepted' ? read('approvalInput') : null;
      const revision = input ? await revisionTransaction(null, input) : null;
      const proposals = {
        findOne: tables.kbProposals.findOne,
        updateMany({filter, values}) {
          const match = {};
          filter({and: terms => terms, string: key => ({eq(value) { match[key] = value; }})});
          return {updatedCount: read('decisionUpdate', {...match, values, plan: revision?.plan})};
        },
      };
      let discard;
      return run({
        ...revision?.tx,
        conn: {repository: name => name === 'kbProposals' ? proposals : revision?.tables[name] ?? tables[name]},
        discardFile(id) { discard = id; },
        emit(event) {
          if (event.type !== 'proposal.decided') return revision.tx.emit(event);
          const {proposal, decision, space, byUserId} = event;
          if (decision !== snapshot.decision || proposal.spaceId !== records.get(spaceKey(space))?.id ||
              (decision !== 'accepted' && (discard ?? null) !== proposal.fileId)) throw new Error('Unexpected proposal decision');
          read('decisionEvent', {id: proposal.id, status: decision, spaceId: proposal.spaceId, fileId: proposal.fileId, byUserId});
        },
      });
    };
  } else if (snapshot.stamp) {
    local.newId = () => read('proposalID');
    local.now = () => new Date(snapshot.stamp);
    local.transaction = run => run({conn: scoped.read(), emit(event) {
      if (event.type !== 'proposal.created' || event.proposal.spaceId !== records.get(spaceKey(event.space))?.id) throw new Error('Unexpected proposal event');
      read('proposalEvent', {id: event.proposal.id});
    }});
  }
  return {viewer: snapshot.actor ? {...viewer, actor: snapshot.actor} : viewer, context: local};
}


export function chunkingForRequests(create, finishExtraction) {
  installRechunk(async input => {
    let plan;
    if (input.extraction) {
      const context = {newId: () => read('revisionID'), async transaction(run) { plan = await revisionTransaction(run, input); }};
      await finishExtraction(context, input.current.id, input.extraction);
      return plan;
    }
    const service = create({
      newId: () => read('revisionID'),
      async transaction(run) { plan = await revisionTransaction(run, input); },
    });
    await service.rechunkDoc(input.doc.id);
    return plan;
  });
  function scoped(viewer, ref) {
    const snapshot = snapshots.get(ref);
    const {context, access, records} = treeContext(viewer, ref);
    let space = records.get(spaceKey(ref)) ?? null;
    let marked = false;
    const spaces = {
      findOne({filter}) {
        if ('id' in filter ? filter.id !== space?.id : spaceKey(filter) !== spaceKey(ref)) throw new Error('Invalid chunking space');
        return space;
      },
      createOne({values}) {
        if (space || spaceKey(values) !== spaceKey(ref)) throw new Error('Invalid chunking target');
        space = values;
      },
      updateMany({filter, values}) {
        if (filter.id !== space?.id) throw new Error('Invalid chunking update');
        space = {...space, ...values};
      },
    };

    context.searchAccess = access;
    context.read = () => ({repository: name => name === 'kbSpaces' ? spaces : undefined});
    context.newId = () => read('spaceID');
    context.now = () => new Date(snapshot.stamp);
    context.settings = () => ({chunking: () => snapshot.defaults});
    context.transaction = run => run({conn: context.read(), emit(event) {
      if (event.type !== 'space.changed' || event.spaceId !== space?.id) throw new Error('Invalid space event');
      marked = true;
    }});
    const service = create(context);
    return {
      get: () => service.get(viewer, ref),
      async set(override) {
        const result = await service.set(viewer, ref, override);
        read('saveChunking', {...space, marked});
        return result;
      },
    };
  }
  return {
    resume() { lifecycle.resumed.push('chunking'); },
    get: (viewer, ref) => scoped(viewer, ref).get(),
    set: (viewer, ref, override) => scoped(viewer, ref).set(override),
  };
}

export function indexContext(viewer, ref) {
  const {context, access, records} = treeContext(viewer, ref);
  const space = records.get(spaceKey(ref));
  const tables = {
    kbSpaces: {findOne: ({filter}) => 'id' in filter ? (filter.id === space?.id ? space : null) : records.get(spaceKey(filter))},
    kbDocs: searchTable('kbDocs'),
  };
  context.read = () => ({repository: name => tables[name]});
  return {context, access};
}

function searchTable(table) {
  return {findMany({filter}) {
    const ids = [], docIds = [], terms = [];
    const field = name => ({
      eq(value) {
        if (name === 'id') ids.push(value);
        else if (name === 'docId') docIds.push(value);
        else if (name !== 'spaceId' && name !== 'aclKey' && !(name === 'ordinal' && value === 0)) throw new Error('Invalid search key');
      },
      empty() {
        if (name !== 'aclKey' && name !== 'archivedAt') throw new Error('Invalid search field');
      },
      includes(term, options) {
        if (name !== (table === 'kbDocs' ? 'title' : 'text') || options.mode !== 'insensitive') throw new Error('Invalid search match');
        terms.push(term);
      },
    });
    filter({and: nodes => nodes, or: nodes => nodes, string: field, text: field, number: field, date: field});
    return read('searchRows', {table, ids, docIds, terms});
  }};
}

function searchService(create, contains, viewer, ref) {
  const key = ref ?? {};
  if (!ref) snapshots.set(key, read('searchAll'));
  const snapshot = snapshots.get(key);
  const {context, access, records} = treeContext(viewer, key);
  const sources = {
    kbSpaces: { findMany: () => [...records.values()] },
    kbDocs: searchTable('kbDocs'),
    kbChunks: searchTable('kbChunks'),
  };
  context.read = () => ({repository: name => sources[name]});
  context.access.space = candidate => records.has(spaceKey(candidate)) ? candidate : null;
  context.searchAccess = access;
  context.onError = message => console.warn(message);
  context.settings = () => ({recall: () => snapshot.recall ?? {}, mayExplain: () => snapshot.mayExplain});
  let rankings;
  const providers = [contains(context.read), ...snapshot.providers.map((name, index) => ({
    name,
    async search(spaces, query, {limit}) {
      rankings ??= suspendKnowledge(read('searchProviders', {limit}));
      return (await rankings)[index];
    },
  }))];
  const rerankers = Array.from({length: snapshot.rerankers}, (_, index) => ({
    name: String(index),
    rerank: (query, candidates) => suspendKnowledge(read('searchRerank', {index, ids: candidates.map(c => c.chunkId)})),
  }));
  return create(context, () => providers, () => rerankers);
}

export function withSearch(docs, create, contains) {
  return {...docs,
    search: (viewer, ref, ...args) => searchService(create, contains, viewer, ref).search(viewer, ref, ...args),
    searchAll: (viewer, ...args) => searchService(create, contains, viewer).searchAll(viewer, ...args),
  };
}

function grantTransaction(context, docs, entries, space, docId) {
  let ids, next = 0;
  context.now = () => new Date();
  context.newId = () => ids[next++];
  context.transaction = async run => {
    const snapshot = read('grantSnapshot');
    ids = snapshot.ids;
    const nodes = new Map(snapshot.nodes.map(node => [node.id, node]));
    const target = nodes.get(docId);
    const plan = {docId, spaceId: space.id, entries: [], keys: Object.create(null)};
    const chunks = new Map();
    const events = new Set();
    let cleared = false;
    const tables = {
      kbDocAccess: {
        deleteMany({filter}) {
          if (filter.docId !== docId || cleared) throw new Error('Invalid grant target');
          cleared = true;
        },
        createOne({values}) {
          if (!cleared || values.docId !== docId) throw new Error('Invalid grant');
          plan.entries.push(values);
        },
        findMany({filter}) {
          if (filter.spaceId !== space.id) throw new Error('Invalid grant space');
          return (snapshot.entries ?? []).concat(plan.entries);
        },
      },
      kbDocs: {
        findMany({filter}) {
          if (filter.spaceId !== space.id) throw new Error('Invalid document space');
          return snapshot.nodes;
        },
        updateMany({filter, values}) {
          if ('accessMode' in values && filter.id === docId) {
            target.accessMode = plan.mode = values.accessMode;
          } else if ('aclKey' in values && nodes.has(filter.id)) {
            plan.keys[filter.id] = values.aclKey;
          } else throw new Error('Invalid document permission change');
        },
      },
      kbChunks: {updateMany({filter, values}) { chunks.set(filter.docId, values.aclKey); }},
    };
    await run({conn: {repository: table => tables[table]}, emit(event) {
      events.add(event.type + ':' + event.docId);
    }});
    if (!cleared || next !== ids.length || !events.has('doc.changed:' + docId)) throw new Error('Incomplete permission change');
    for (const [id, key] of Object.entries(plan.keys)) {
      if (chunks.get(id) !== key || (nodes.get(id).kind !== 'folder' && !events.has('chunks.changed:' + id))) {
        throw new Error('Incomplete index permission change');
      }
    }
    read('stageGrants', plan);
    docs.find(doc => doc.id === docId).accessMode = plan.mode;
    for (let i = entries.length - 1; i >= 0; i--) if (entries[i].docId === docId) entries.splice(i, 1);
    entries.push(...plan.entries);
  };
}


function permissionsFor(viewer, ref, writeId) {
  if (!ref) {
    const data = read('permissionContext');
    ref = data.chain[0].ref;
    snapshots.set(ref, data);
  }
  const {context, access, records, treeDocs, grants} = treeContext(viewer, ref);
  const space = records.get(spaceKey(ref));
  const docs = treeDocs.get(space?.id) ?? [];
  const entries = grants.get(space?.id) ?? [];
  const sources = {
    kbDocs: {findOne: ({filter}) => docs.find(doc => doc.id === filter.id)},
    kbSpaces: {findOne: ({filter}) => filter.id === space?.id ? space : null},
    kbDocAccess: {findMany(input) {
      const ids = input.filter({or: array => new Set(array), string(field) {
        if (field !== 'docId') throw new Error('Unsupported access lookup');
        return {eq: id => id};
      }});
      return entries.filter(entry => ids.has(entry.docId));
    }},
  };
  context.read = () => ({repository: table => sources[table]});
  context.accessCheck = access;
  context.onError = message => console.warn(message);
  context.subjects = createSubjects(context.onError);
  for (const definition of read('subjectTypes')) {
    const type = definition.type;
    context.subjects.register({
      ...definition,
      describe: ids => read('describeSubjects', {type, ids}),
      search: (query, {space, limit}) => read('searchSubjects', {type, space, query, limit}) ?? [],
    });
  }
  if (writeId) grantTransaction(context, docs, entries, space, writeId);
  return createPermissionService(context);
}
export const permissions = {
  authorize: (viewer,id) => permissionsFor(viewer).authorize(viewer,id),
  replace: (viewer,id,input) => permissionsFor(viewer,undefined,id).replace(viewer,id,input),
  get: (viewer,id) => permissionsFor(viewer).get(viewer,id),
  effective: (viewer,id) => permissionsFor(viewer).effective(viewer,id),
  subjects: (viewer,ref,q,options) => permissionsFor(viewer,ref).subjects(viewer,ref,q,options),
};

function adminService(instances) {
  const {settings, generations, ready, dependencyReason, models, provider} = read('indexAdmin');
  const tables = {
    kbIndexingSettings: {findOne: ({filter}) => filter.id === 'global' ? settings : null},
    kbIndexGenerations: {findOne: ({filter}) => generations[filter.id]},
    kbIndexWork: {findOne: ({filter}) => generations[filter.generationId].groups.find(group => group.state === filter.state)},
  };
  return management({
    ready, dependencyReason,
    database: {connection: () => ({repository: name => tables[name]})},
    instances,
    embedding: () => provider ? {catalog: () => models ?? []} : null,
  }).service;
}


async function changeIndex(instances, operation, context, input) {
  const snapshot = read('indexAdmin');
  const {settings, previous, generation} = snapshot;
  const edits = {updates: []};
  const tables = {
    kbIndexingSettings: {
      findOne: ({filter}) => filter.id === 'global' ? settings : null,
      updateMany({filter, values}) {
        if (filter.id !== 'global' || edits.settings) throw new Error('Unexpected settings write');
        edits.settings = values;
      },
    },
    kbIndexRequests: {
      findOne: () => previous,
      createOne({values}) {
        if (edits.request) throw new Error('Duplicate index request');
        edits.request = values;
      },
    },
    kbIndexGenerations: {
      findOne: ({filter}) => filter.id === generation?.id ? generation : null,
      updateMany: op => edits.updates.push(op),
      createOne({values}) {
        if (edits.generation) throw new Error('Duplicate index generation');
        edits.generation = values;
      },
    },
    kbIndexWork: {updateMany(op) { edits.work = op; }},
  };
  const connection = {repository: name => tables[name]};
  const runtime = management({
    ...snapshot, instances, database: {connection: () => connection},
    embedding: () => snapshot.provider ? {
      identity() {
        if (!snapshot.identity) throw invalid(snapshot.reason ?? 'INDEXING_UNAVAILABLE',
          snapshot.reason === 'INDEXING_MODEL_UNKNOWN' ? 'Unknown Embedding model.' : 'Indexing is unavailable.');
        return snapshot.identity;
      },
    } : null,
    tx: run => run(connection, settings),
    newId: () => read('indexID'),
    hash: text => read('indexRequestHash', {text}),
    dispatch(id) { edits.dispatch = id; },
  });
  const receipt = await runtime.service[operation](context, input);
  if (edits.request) read('indexStage', edits);
  return receipt;
}

export function createKnowledgeIndexing({knowledge, registry, indexing}) {
  const instances = parseIndexingInstances(indexing, registry);
  const submit = operation => (context, input) => changeIndex(instances, operation, context, input);
  const query = method => context => adminService(instances)[method](context);
  let release;
  return {
    service: {
      save: submit('save'), retry: submit('retry'), rebuild: submit('rebuild'),
      settings: query('settings'), instances: query('instances'), models: query('models'), status: query('status'),
    },
    start() {
      release = attachIndexer({knowledge, onError(message) { throw new Error(message); }}, {
        reindex: id => read('reindex', {id}),
        unfinished: (spaceId, limit) => read('unfinished', {spaceId, limit}),
        states(keys) {
          if (!keys.length) return read('work') == null ? null : new Map();
          const work = read('work', {id: keys[0].docId});
          if (work === null) return null;
          const state = work.state === 'failed' || work.state === 'done' ? work.state : 'pending';
          const value = {state, error: state === 'failed' ? 'Knowledge indexing failed.' : null};
          return new Map(keys.map(key => [key.docId + ':' + key.ordinal, value]));
        },
      });
      registry.seal();
    },
    close() {
      release?.();
      release = undefined;
    },
  };
}
