import { createServiceToken } from '@nocobase/service-provider';
import { installMail } from 'nocobase-tsroutes:bridge';

export const mailProviderRegistryToken = createServiceToken('@nocobase/app-plugin-mail/providers');
const providers = new Map();
let sealed = false;
const registry = Object.freeze({
  register(definition) {
    if (sealed || providers.has(definition.type) || typeof definition.connection?.connect !== 'function' ||
        typeof definition.createAdapter !== 'function') throw new Error('Invalid mail provider registration');
    providers.set(definition.type, definition);
  },
});

import { decode, encoder } from 'nocobase-tsroutes:binary';

class UTF8Encoder {
  encode(text = '') {
    const value = __nocobaseHost('mail.utf8', { text: String(text) });
    if (value.error) throw new Error('Mail text encoding failed');
    return decode(value.value);
  }
}

// Byte streams produced by the provider stay in its invocation until the last read.
class ByteStream {
  constructor(source) {
    const chunks = [];
    let closed = false, failure, locked = false;
    const controller = Object.freeze({
      enqueue(bytes) {
        if (closed || !(bytes instanceof Uint8Array)) throw new Error('Invalid mail stream chunk');
        chunks.push(bytes);
      },
      close() { closed = true; },
      error(err) { failure = err; closed = true; },
    });
    const started = source.start?.(controller);
    this.getReader = () => {
      if (locked) throw new Error('Stream locked');
      locked = true;
      let released = false;
      return {
        async read() {
          if (released) throw new Error('Reader released');
          await started;
          if (!chunks.length && !closed) await source.pull?.(controller);
          if (failure) throw failure;
          if (chunks.length) return { done: false, value: chunks.shift() };
          if (!closed) throw new Error('Mail stream did not complete');
          return { done: true };
        },
        async cancel(reason) { chunks.length = 0; closed = true; await source.cancel?.(reason); },
        releaseLock() { if (!released) locked = false; released = true; },
      };
    };
  }
}

async function readContent(stream, size) {
  const reader = stream.getReader();
  let count = 0;
  const content = encoder();
  try {
    for (;;) {
      const chunk = await reader.read();
      if (chunk.done) break;
      count += chunk.value.byteLength;
      if (count > size) throw new Error('Oversized mail attachment');
      content.append(chunk.value);
    }
    if (size !== undefined && size !== count) throw new Error('Incomplete mail attachment');
    return content.finish();
  } finally { reader.releaseLock(); }
}

async function invoke({ method, account, input, publicBasePath }) {
  const config = account.provider;
  const definition = providers.get(config.type);
  if (!definition) throw new Error('Unknown mail provider');
  let credential, reference;
  const context = { publicBasePath, credentials: Object.freeze({
    async put(value, options) {
      if (method !== 'connect' || reference || options?.purpose !== 'account' ||
          value.provider !== config.type || Object.keys(value).length !== 1) throw new Error('Invalid mail credential');
      credential = { provider: config.type };
      reference = crypto.randomUUID();
      return reference;
    },
  }) };
  if (method === 'connect') {
    const result = await definition.connection.connect(context, config, input);
    if (!result.ok) return result;
    const { address, displayName, authorizationSubject, credentialReference, identities, scopes } = result.value;
    if (!reference || credentialReference !== reference) throw new Error('Invalid mail credential reference');
    return { ok: true, value: { address, displayName, authorizationSubject, identities, credential: { ...credential, scopes } } };
  }
  const adapter = await definition.createAdapter(context, config, account);
  try {
    switch (method) {
      case 'getCurrentSyncCursor': return await adapter.getCurrentSyncCursor();
      case 'listFolders': case 'listMessages': case 'listChanges': return await adapter[method](input);
      case 'setRead': case 'setStarred': return await adapter[method](input.providerMessageId, input.value);
      case 'getMessage':
        if (!adapter.getMessage) return {ok: false, error: {code: 'MAIL_PROVIDER_OPERATION_UNSUPPORTED', category: 'configuration', retryable: false}};
        return await adapter.getMessage(input.providerMessageId);
      case 'getAttachment': {
        const result = await adapter.getAttachment(input.providerMessageId, input.providerAttachmentId);
        if (!result.ok) return result;
        const { stream, ...meta } = result.value;
        return { ok: true, value: { ...meta, content: await readContent(stream, meta.size) } };
      }
      case 'sendMessage': {
        input.message.attachments = (input.message.attachments ?? []).map(({ content, ...metadata }) => ({
          ...metadata,
          async open() {
            return new ByteStream({ start(controller) { controller.enqueue(decode(content)); controller.close(); } });
          },
        }));
        return { ok: true, value: await adapter.sendMessage(input) };
      }
      default: throw new Error('Unsupported mail provider operation');
    }
  } finally { await adapter.close?.(); }
}

installMail({
  register(container) {
    globalThis.TextEncoder ??= UTF8Encoder;
    globalThis.ReadableStream ??= ByteStream;
    container.instance(mailProviderRegistryToken, registry);
  },
  boot() {
    sealed = true;
    return [...providers.values()].map(({ type, label, capabilities }) => ({ type, label, capabilities }));
  },
  invoke,
});
