import { ApiError, installMailCore } from 'nocobase-tsroutes:bridge';
import { mailOAuthCallbackRoutes } from './callbacks/oauth-callback.js';
import { mailPushWebhookRoutes } from './callbacks/push-webhook.js';
import { DriveMailOutboundAttachmentStorage } from './outbound-attachments.js';
import { mailAttachmentStorageUnavailable, mailFailedPrecondition } from './services/errors.js';
import { MailAccountRemovalsStore } from './store/account-removals.js';
import { MailAccountRemovals } from './runtime/account-removals.js';
import { pruneMessagesOutsideSyncFolders } from './store/message-writes.js';
import { mailMetadata, messageQuery } from 'nocobase-tsroutes:mail-metadata';
import { mailProviderRegistryToken } from './tokens.js';
import { loggingToken } from '@nocobase/app-server/logging';

function call(method, payload = {}) {
  const result = __nocobaseHost('mailCore.' + method, payload);
  if (Object.hasOwn(result, 'error')) throw new Error('Mail host rejected ' + method);
  return result.value;
}

export function saveSentCopy(accountId, message) {
  return call('meta.sentCopy', {accountId, message});
}

export function draftAttachment(id) {
  return call('meta.draftAttachment', { id }) ?? undefined;
}

let registry;
const settingsViews = new WeakMap();
function currentSettings() { return settingsViews.get(output()); }
function loadSettings(view) {
  view.byPath = new Map(view.items.map(item => [item.path, item]));
  view.groups = [{
    path: 'mail.providers', writable: view.writable, discriminator: 'type',
    keyPattern: '^[A-Za-z][A-Za-z0-9_-]{0,63}$', reserved: ['constructor', 'prototype'], protected: [],
    variants: Object.fromEntries(Object.entries(view.fields).map(([name, fields]) => [name, {fields: fields.map(path => ({path}))}])),
  }];
  settingsViews.set(output(), view);
}
function configure(base) {
  return Object.freeze({
    ...base,
    get(path) {
      const view = currentSettings();
      if (!view) return base.get(path);
      return path.split('.').reduce((object, key) => object && Object.hasOwn(object, key) ? object[key] : undefined, view.settings);
    },
    items: () => currentSettings().items,
    layers: () => currentSettings().layers,
    isStored: path => currentSettings().byPath.get(path)?.stored === true,
    isSensitive: path => /\.(clientSecret|password|apiKey|secret|pushWebhookSecret)$/.test(path),
    provenance: path => currentSettings().byPath.get(path),
    namedEntries: () => currentSettings().groups,
    revisions: () => ({store: currentSettings().revision}),
    status: () => ({store: {name: currentSettings().store}}),
    async update(changes, {actor, expectedRevision}) {
      const {snapshot, failure, ...result} = call('meta.saveSettings', {actor, expectedRevision, changes});
      if (failure) throw new ApiError(failure);
      loadSettings(snapshot);
      return result;
    },
    toApiError: error => error instanceof ApiError && error.domain === 'config' ? error.options : undefined,
  });
}

export function describeAudit(spec) {
  if (spec !== false) throw new Error('Mail configuration requests must exclude bodies from auditing');
  return async function mailConfigurationAudit(ctx, next) { await next(); };
}

export function listProviderConfigs() {
  const view = currentSettings();
  if (!view) return call('providers');
  return view.order.map(name => {
    const {type, title, enabled} = view.settings.mail.providers[name];
    return {name, type, title, enabled};
  });
}

export function randomBytes(size) {
  const value = call('random', {size});
  return {toString(encoding) {
    if (encoding !== 'base64url') throw new Error('Unsupported mail byte encoding');
    return value;
  }};
}

export const mailOwners = {
  list: ({ userIds }) => call('meta.owners', { userIds }),
};

export function mailBatchSize(defaultValue) {
  return registry ? call('meta.batchSize') : defaultValue();
}

export function mailInterval(defaultValue) {
  return registry ? call('meta.connectInterval') : defaultValue();
}

export function browserActor() { return call('meta.browserActor') || undefined; }
export function exchangeCode(context, config, {redirectUri,state,code,codeVerifier}) {
  return mailCommand('provider', {redirectUri,state,code,codeVerifier});
}

const credentials = Object.freeze({
  async get(handle) { return call('meta.verifier', {handle}); },
  async delete(handle) { call('meta.releaseCredential', {handle}); },
});
export const mailConnection = Object.freeze({
  connect(context, {type, name}, {address, displayName, password}) {
    return mailCommand('provider', {type, name, address, displayName, password});
  },
});
export function prepareAuthorization({redirectUri, browserBinding}) {
  return call('meta.prepareAuthorization', {redirectUri, browserBinding});
}

export const mailAuthorization = Object.freeze({
  credentials,
  providerContext: {credentials},
  resolveProviderConfig(provider) {
    const config = call('meta.connectConfig', provider);
    if (!config) {
      throw mailFailedPrecondition('MAIL_PROVIDER_UNAVAILABLE', 'The mail Provider configuration is unavailable.');
    }
    return config === true ? provider : config;
  },
});

export function webhookLimit({maxSize, onError}) {
  return (ctx, next) => Number(ctx.req.header('content-length') ?? 0) > maxSize ? onError(ctx) : next();
}
export function createGooglePushTokenVerifier() {
  return async () => call('push.verified');
}

export function mailRuntime(container) {
  return {
    start() {
      registry = container.resolve(mailProviderRegistryToken);
      for (const entry of call('start')) {
        customTypes.add(entry.type);
        registry.register({ ...entry, connection: mailConnection });
      }
    },
    async schedulePushSyncBatch(accounts) { call('push.schedule', {ids: accounts.map(a => a.id)}); },
    kick() { call('meta.kick'); },
    close() { registry = undefined; },
  };
}

const pending = new Map();
const customTypes = new Set();
let output;
export function bindMessageTarget(target) {
  call('meta.target', target);
}

function providerCommand(accountId, method, providerId, value, destination, messageId) {
  const id = call('provider', {accountId, method, providerId, value, destination, messageId});
  return new Promise(resolve => pending.set(id, {output: output(), resolve}));
}

async function download(command) {
  const id = call('provider', command);
  const result = await new Promise(resolve => pending.set(id, {output: output(), resolve}));
  if (result.ok) {
    const value = result.value;
    value.stream = Uint8Array.from(value.reference, ch => ch.charCodeAt(0));
    delete value.reference;
  }
  return result;
}

function mailCommand(method, command) {
  const id = call(method, command);
  return new Promise(resolve => pending.set(id, {output: output(), resolve}));
}

export function mailStorage(store) {
  return {
    create(owner, input) {
      const disk = call('meta.uploadDisk');
      if (!disk) throw mailAttachmentStorageUnavailable();
      const drive = {
        use: () => ({
          putStream: (key, handle, options) => mailCommand('provider', {
            key, handle, disk, size: options.contentLength, type: options.contentType,
          }),
          delete: key => mailCommand('discardUpload', {key}),
        }),
      };
      return new DriveMailOutboundAttachmentStorage(store, drive, disk).create(owner, input);
    },
    async open(owner, attachmentId) {
      const result = await download({kind: 'uploaded', owner, attachmentId});
      return {attachment: result.attachment, stream: result.value.stream};
    },
  };
}

class MessageAdapter {
  constructor(account) {
    this.account = account;
    this.capabilities = registry.definition(account.provider.type).capabilities;
    if (customTypes.has(account.provider.type)) {
      this.moveMessage = undefined;
      this.deleteMessage = undefined;
    }
  }
  sendMessage({trackingId, identity}) {
    return mailCommand('provider', {trackingId, accountId: this.account.id, identityId: identity.id});
  }
  async getMessage(providerId) {
    const result = await providerCommand(this.account.id, 'content', providerId);
    if (!result.ok && result.error.code === 'MAIL_PROVIDER_OPERATION_UNSUPPORTED') {
      throw mailFailedPrecondition(result.error.code, 'The mail Provider cannot load message content.');
    }
    return result;
  }
  getAttachment(providerId, attachmentId) {
    return download({kind: 'attachment', accountId: this.account.id, providerId, attachmentId});
  }
  getOriginalMessage(providerId) {
    return download({kind: 'original', accountId: this.account.id, providerId});
  }
  setRead(id, value) { return providerCommand(this.account.id, 'read', id, value); }
  setStarred(id, value) { return providerCommand(this.account.id, 'starred', id, value); }
  moveMessage(id, destination) { return providerCommand(this.account.id, 'move', id, undefined, destination); }
  deleteMessage(id, permanently) { return providerCommand(this.account.id, 'delete', id, permanently); }
}

export class ImapSmtpAdapter extends MessageAdapter {
  persistsLocations = true;
  forMessage(messageId, providerId, operation) {
    const allowed = operation === 'flags' ? ['read', 'starred'] : [operation];
    const send = (method, id, value, destination) => {
      if (id !== providerId || !allowed.includes(method)) throw new Error('Invalid IMAP operation');
      return providerCommand(this.account.id, method, id, value, destination, messageId);
    };
    return Object.assign(new ImapSmtpAdapter(this.account), {
      setRead: (id, value) => send('read', id, value),
      setStarred: (id, value) => send('starred', id, value),
      moveMessage: (id, destination) => send('move', id, undefined, destination),
      deleteMessage: (id, permanently) => send('delete', id, permanently),
    });
  }
}

export const mailAdapters = {
  resolve(account) {
    return account.provider.type === 'imap-smtp' ? new ImapSmtpAdapter(account) : new MessageAdapter(account);
  },
};

const removalQuery = messageQuery((method, statement) => {
  const operation = statement.deleting ? 'delete' : statement.data ? 'update' : 'select';
  return call('removal.' + operation, statement);
}).query();
const removalRunner = new MailAccountRemovals({
  store: new MailAccountRemovalsStore({
    query: () => removalQuery,
    async transaction(fn) {
      call('removal.begin');
      try {
        const value = await fn({query: removalQuery});
        call('removal.commit');
        return value;
      } catch (error) {
        call('removal.rollback');
        throw error;
      }
    },
  }),
  cleanup() {
    const id = call('removal.cleanup');
    return new Promise(resolve => pending.set(id, {output: output(), resolve}));
  },
});

installMailCore({
  configure,
  refresh() { loadSettings(call('meta.settings')); },
  async uploadForm() {
    const {invalid, name, type, size, handle} = call('meta.uploadForm');
    if (invalid) throw new TypeError('Invalid multipart data');
    const form = new FormData();
    if (handle) {
      const file = new File([], name, {type});
      Object.defineProperties(file, {size: {value: size}, stream: {value: () => handle}});
      form.append('file', file);
    }
    return form;
  },
  async callback(container, {url, cookie, base, mail, app}) {
    const config = {get: key => key === 'mail' ? mail : key === 'app' ? app : undefined};
    const router = mailOAuthCallbackRoutes.createRouter({container, config, publicBasePath: base});
    const answer = await router.fetch(new Request(url, {headers: {cookie}}));
    return {status: answer.status, location: answer.headers.get('location'), cookie: answer.headers.get('set-cookie')};
  },
  async webhook(container, {path, settings, body}) {
    const router = mailPushWebhookRoutes.createRouter({container, config: {get: key => key === 'mail' ? settings : undefined}});
    const request = new Request('http://localhost' + path, {
      method: 'POST', headers: {'content-type': 'application/json'}, body,
    });
    const response = await router.fetch(request);
    return {status: response.status, body: await response.text()};
  },
  removeBatch: () => removalRunner.runBatch(),
  register(container, active) {
    output = active;
    container.instance(loggingToken, {getLogger: () => globalThis.console});
  },
  async prune({accountId, selection}) {
    await pruneMessagesOutsideSyncFolders(messageQuery(call).query(), accountId, selection);
    return true;
  },
  resume({id, result, discard}) {
    const request = pending.get(id);
    if (!request) throw new Error('Expired Mail Provider request');
    pending.delete(id);
    if (!discard) request.resolve(result);
    return request.output;
  },
  database: mailMetadata(call),
});
