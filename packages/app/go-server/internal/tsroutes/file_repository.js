import { createServiceToken } from '@nocobase/service-provider';
import { installFileRepository } from 'nocobase-tsroutes:bridge';
import { ServerFileRepositoryManager, normalizeAccessPath, normalizeStoragePrefix } from './repository.js';
import { serverFileRepositoryManagerToken } from './token.js';
import { defineFileRepositoryApiRoutes as defineRoutes } from './routes.js';
import { normalizeRepositoryPolicy } from 'nocobase-tsroutes:normalize-policy';

export const driveManagerToken = createServiceToken('@nocobase/app-server/drive');
export const Readable = { fromWeb: stream => stream, toWeb: stream => stream };
export const signedUrlsForceDisposition = driver => driver.remote;
export const Buffer = { from: text => new TextDecoder().decode(new TextEncoder().encode(text)) };
const definitions = [];
const streams = new WeakMap();
const downloads = new WeakSet();
const sessions = new Map();
let current;

export function defineFileRepositoryApiRoutes(options) {
  const routes = defineRoutes(options);
  for (const entry of options.repositories) {
    const { name, collection = name, connection, disk, accessMode, actions, policy } = entry;
    if (typeof policy === 'function') throw new Error('File repository requires an authenticated static policy');
    definitions.push({ name, collection, connection, disk, accessMode,
      storagePrefix: normalizeStoragePrefix(entry.storagePrefix),
      accessPath: normalizeAccessPath(entry.accessPath ?? '/uploads/' + name),
      uploadOne: actions.uploadOne, uploadMany: actions.uploadMany, policy: normalizeRepositoryPolicy(policy) });
  }
  return routes;
}

// The request owns the spool and all open objects. Suspensions carry only metadata.
function step(op, args = {}) {
  const state = current;
  if (!state || state.closed) throw new Error('File request expired');
  return new Promise((resolve, reject) => {
    state.waiters.push({ resolve, reject });
    (state.output.fileSteps ??= []).push({ op, ...args });
    sessions.set(state.info.id, state);
  });
}
function resume({ id, replies, frame, close }) {
  const state = sessions.get(id);
  if (close) {
    sessions.delete(id);
    if (state) state.closed = true;
    return {};
  }
  if (!state) throw new Error('File request not found');
  if (frame !== undefined) return { frame: state.stream.apply(frame) };
  sessions.delete(id);
  current = state;
  delete state.output.fileSteps;
  const waiting = state.waiters.splice(0);
  if (waiting.length !== replies.length) throw new Error('Invalid file continuation');
  replies.forEach(({ value, error }, i) => {
    if (error) waiting[i].reject(Object.assign(new Error('File operation failed'), { code: error }));
    else waiting[i].resolve(value);
  });
  return state.output;
}

class StagedFile extends File {
  #size;
  #handle;
  constructor(part) {
    super([], part.name, { type: part.type });
    this.#size = part.size;
    this.#handle = part.handle;
  }
  get size() { return this.#size; }
  stream() {
    const token = Object.freeze({});
    streams.set(token, this.#handle);
    return token;
  }
}
export function guardMultipart(body, boundary, limits) {
  let violation;
  return { violation: () => violation, stream: { async formData() {
    let parts;
    try { parts = await step('form', { boundary, ...limits }); }
    catch (error) { violation = error.code; throw error; }
    const entries = parts.map(p => [p.field, p.handle ? new StagedFile(p) : '']);
    return { entries: () => entries.values(), getAll: key => entries.filter(([k]) => k === key).map(([, v]) => v) };
  } } };
}
export class Request {
  constructor(url, { body }) { this.body = body; }
  formData() { return this.body.formData(); }
}

// reporouter writes complete UTF-8 NDJSON frames, one at a time. Run the upstream
// transforms per write; backpressure and the lifetime of the cursor stay in Go.
export class TransformStream {
  constructor(transformer) { this.transformer = transformer; }
}
export class TextEncoderStream extends TransformStream {
  constructor() { super({ transform(value, controller) { controller.enqueue(value); } }); }
}
class Frames {
  chain = [];
  pipeThrough(transform) { this.chain.push(transform.transformer); return this; }
  apply(frame) {
    let chunks = [new TextEncoder().encode(frame)];
    for (const transformer of this.chain) {
      const next = [];
      for (const chunk of chunks) transformer.transform(chunk, { enqueue: value => next.push(value) });
      chunks = next;
    }
    return chunks.join('');
  }
}
export class Response extends globalThis.Response {
  #frames;
  constructor(body, init) {
    super(body instanceof Frames ? null : body, init);
    if (body instanceof Frames) this.#frames = body;
  }
  get body() { return this.#frames ?? super.body; }
  static json(value, init) { return new Response(JSON.stringify(value), init); }
}
async function query() {
  const { type, body, status } = await step('query');
  return new Response(type.startsWith('application/x-ndjson') ? new Frames() : body, { status, headers: { 'content-type': type } });
}
function capture(result) {
  if (downloads.has(result?.body)) return 'download';
  if (!(result instanceof Response) || !(result.body instanceof Frames)) return;
  current.stream = result.body;
  sessions.set(current.info.id, current);
  return 'frames';
}
function create(container) {
  const drive = {
    getUploadLimit(disk) {
      if (disk !== current.info.disk) throw new Error('Unexpected upload disk');
      return { maxFileSizeMb: current.info.limit };
    },
    use(disk) {
      if (disk !== current.info.disk) throw new Error('Unexpected file disk');
      const metadata = new Map();
      return {
        driver: { remote: current.info.remote },
        async putStream(key, token, options) {
          const handle = streams.get(token);
          if (!handle) throw new Error('Invalid upload stream');
          streams.delete(token);
          metadata.set(key, await step('put', { key, handle, size: options.contentLength }));
        },
        getMetaData: key => metadata.get(key),
        delete: key => step('delete', { key }),
        exists: key => step('exists', { key }),
        async getStream(key) {
          await step('open', { key });
          const token = Object.freeze({});
          downloads.add(token);
          return token;
        },
        getSignedUrl: key => step('sign', { key }),
      };
    },
  };
  const database = {
    connection: connection => ({ collections: { get(collection) {
      if (collection !== current.info.collection || connection !== current.info.connection) throw new Error('Unexpected file collection');
      return current.info.definition;
    } } }),
    repository(collection, connection) {
      return {
        withPolicy(policy) {
          const create = values => {
            if (!policy.create) throw new Error('File creation forbidden');
            return step('insert', { collection, connection, values });
          };
          return { createOne: ({ values }) => create([values]), createMany: ({ values }) => create(values) };
        },
        exists: ({ filter }) => step('claimed', { collection, connection, ...filter }),
        findOne: ({ filter }) => step('find', { collection, connection, recordID: filter.id }),
      };
    },
  };
  container.instance(driveManagerToken, drive);
  container.instance(serverFileRepositoryManagerToken, new ServerFileRepositoryManager(database, drive));
}
installFileRepository({ create, definitions, normalizeRepositoryPolicy, query, resume, capture,
  begin(info, output) { current = { info, output, waiters: [] }; },
});
