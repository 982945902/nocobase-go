import { createServiceToken } from '@nocobase/service-provider';
import { installWebPush } from 'nocobase-tsroutes:bridge';
import { PushError, PushTransportError, PUSH_SECRET_PURPOSE } from './subscriptions.js';

export const cachingToken = createServiceToken('caching');
export const secretsServiceToken = createServiceToken('secrets');
export const loggingToken = createServiceToken('logging');
export const notificationServiceToken = createServiceToken('@nocobase/app-plugin-notification/service');

function call(method, data = {}) {
  const response = __nocobaseHost('webPush.' + method, data);
  if (Object.hasOwn(response, 'error')) throw new Error(response.error);
  return response.value;
}

export function requireSignInSession() {
  return async (context, next) => {
    if (call('session') !== context.get('auth')?.user.id) throw new Error('Web Push identity changed');
    await next();
  };
}

export function createHash(algorithm) {
  if (algorithm !== 'sha256') throw new Error('Unsupported Web Push digest');
  return { update(endpoint) { return { digest(format) {
    if (format !== 'hex') throw new Error('Unsupported Web Push encoding');
    return call('hash', { endpoint });
  } }; } };
}

const keys = new WeakMap();
export function vapidKeys(key) {
  if (!keys.has(key)) throw new Error('Expected a Web Push key reference');
  return { publicKey: keys.get(key) };
}

const devices = new WeakMap();
export function createPushTransport() {
  let closed = false;
  return {
    async send(device, payload, config, signal, options) {
      if (closed || !devices.has(device) || signal.aborted) throw new PushError('unavailable');
      const result = call('send', { ...devices.get(device), payload, ...options });
      if (result.unavailable) throw new PushError('unavailable');
      if (!result.status) throw new PushTransportError('Web Push transport failed', result.sent);
      return result.status;
    },
    async close() { closed = true; },
  };
}

export function createSecretsTableStore(store) {
  if (store.table !== 'webPushSubscriptions' || store.columns.length !== 1 || store.columns[0].column !== 'subscriptionSealed' || store.columns[0].purpose !== PUSH_SECRET_PURPOSE) throw new Error('Unsupported Web Push secret store');
  return store;
}

let runtime, store;
function deviceRef({ id, userId, subscriptionSealed }) {
  return { id, userId, sealed: subscriptionSealed };
}
async function send(message, recipient) {
  const input = { recipient, message, signal: new AbortController().signal };
  return runtime.provider.send({ ...input, message: await runtime.channel.prepare(input) });
}

installWebPush({
  config(path, fallback) {
    if (path !== 'push' && !path.startsWith('push.')) return fallback(path);
    const { publicKey, ...settings } = call('settings');
    if (publicKey) {
      settings.privateKey = Object.freeze({});
      keys.set(settings.privateKey, publicKey);
    }
    return path === 'push' ? settings : settings[path.slice(5)];
  },
  register(container) {
    container.instance(secretsServiceToken, {
      get ready() { return call('ready'); },
      registerStore(value) {
        if (store || value.name !== 'web-push/subscriptions') throw new Error('Invalid Web Push store');
        store = value;
      },
      seal(value, { purpose, aad: [id, userId] }) {
        return call('seal', { purpose, id, userId, value });
      },
      open(sealed, { purpose, aad: [id, userId] }) {
        return JSON.stringify(call('key', { purpose, id, userId, sealed }));
      },
    });
    container.instance(cachingToken, { getCounter({ namespace }) {
      if (namespace !== 'web-push-test') throw new Error('Invalid push counter');
      return {
        increment: async (userId, amount, ttl) => call('increment', { userId, amount, ttl }),
        reset: async userId => call('reset', { userId }),
      };
    } });
    container.instance(notificationServiceToken, {
      async sendTransient({ channel, message }) {
        const { recipients, message: validated } = runtime.channel.validateMessage(message);
        if (recipients.length !== 1 || !call('test', { channel, ...recipients[0] })) throw new PushError('unavailable');
        return [await send(validated, recipients[0])];
      },
    });
  },
  async boot(container, entry, registry) {
    if (!store) throw new Error('Missing Web Push secret store');
    const service = container.resolve(entry.webPushServiceToken);
    // Only the VAPID version is needed for stale(). The transport redeems the sealed row in Go.
    service.subscriptions.open = row => {
      const ref = Object.freeze({});
      devices.set(ref, deviceRef(row));
      return ref;
    };
    runtime = await registry.channelType('web-push').create({ container }, { type: 'web-push' });
  },
  async invoke({ operation, userId, message, recipient }) {
    switch (operation) {
      case 'resolve': return (await runtime.audience.resolveUsers([userId])).get(userId) ?? [];
      case 'compose': return runtime.audience.compose(message, [recipient]);
      case 'validate': return runtime.channel.validateMessage(message);
      case 'send': return send(message, recipient);
      default: throw new Error('Unsupported Web Push operation');
    }
  },
});
