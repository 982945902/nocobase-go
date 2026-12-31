import { createServiceToken } from '@nocobase/service-provider';
import { RepositoryError, queryInterface } from '@nocobase/db';
import { SmsChannel } from '@nocobase/app-plugin-notification-providers/sms';
import { encode } from 'nocobase-tsroutes:binary';
import { installVerification } from 'nocobase-tsroutes:bridge';

function call(method, payload = {}) {
  const response = __nocobaseHost('verification.' + method, payload);
  if (Object.hasOwn(response, 'error')) throw new Error(response.error);
  return response.value;
}

export const cachingToken = createServiceToken('caching');
export const secretsServiceToken = createServiceToken('secrets');
export const loggingToken = createServiceToken('logging');
export const notificationServiceToken = createServiceToken('notification');
export const getClientAddress = () => call('address');
export const isServiceAccount = user => user?.kind === 'service';

function session(context) {
  const identity = call('session');
  if ((context.get('auth')?.user.id ?? '') !== identity.userId) throw new Error('Verification identity changed');
  return identity;
}
export function requireSignInSession() {
  return async (context, next) => {
    session(context);
    await next();
  };
}

function repository(table) {
  async function execute(action, options) {
    const result = call('repository', { ...options, table, action });
    if (result?.conflict === '23505') throw Object.assign(new Error('Unique constraint violation'), { code: result.conflict });
    if (result?.conflict) throw new RepositoryError({ reason: result.conflict, message: 'Verification record changed' });
    return result ?? undefined;
  }
  return Object.freeze({
    findOne: options => execute('findOne', options),
    createOne: options => execute('createOne', options),
    updateOne: options => execute('updateOne', options),
  });
}

const handles = new WeakMap();
function keyring(purpose) {
  if (purpose !== 'nocobase/verification/code') throw new Error('Invalid verification purpose');
  return call('versions').map(version => {
    const value = Object.freeze({});
    handles.set(value, version);
    return { version, value };
  });
}
function digest(algorithm, version) {
  if (algorithm !== 'sha256') throw new TypeError('Expected SHA-256');
  let data = '';
  return {
    update(text) {
      if (typeof text !== 'string' || data === undefined) throw new TypeError('Expected digest text');
      data += text;
      return this;
    },
    digest(format) {
      if (format !== 'hex' || data === undefined) throw new TypeError('Expected a hexadecimal digest');
      const result = call('digest', { data, version });
      data = undefined;
      return result;
    },
  };
}
export const createHash = algorithm => digest(algorithm);
export function createHmac(algorithm, key) {
  if (!handles.has(key)) throw new TypeError('Expected a verification key handle');
  return digest(algorithm, handles.get(key));
}
export function randomInt(min, max) {
  if (min !== 0 || max !== 1_000_000) throw new RangeError('Unsupported verification range');
  return call('code');
}
export function randomBytes(size) {
  if (size !== 32) throw new RangeError('Unsupported credential size');
  const token = call('token');
  return { toString(format) {
    if (format !== 'base64url') throw new TypeError('Expected base64url');
    return token;
  } };
}
export const Buffer = { from(hex, encoding) {
  if (encoding !== 'hex' || !/^[0-9a-f]{64}$/i.test(hex)) throw new TypeError('Invalid digest');
  return Uint8Array.from(hex.match(/../g), pair => parseInt(pair, 16));
} };
export const timingSafeEqual = (left, right) => call('equal', { left: encode(left), right: encode(right) });

installVerification({
  database: { repository, query: () => queryInterface(spec => {
    const [filter] = spec.where ?? [];
    if (spec.operation !== 'select' || spec.table !== 'userPhones' || spec.columns?.join(',') !== 'userId,phone' ||
        spec.where.length !== 1 || filter.column !== 'userId' || filter.operator !== 'in') throw new Error('Invalid phone directory query');
    return call('phones', { ids: filter.value });
  }) },
  async recipients(container, { ids, templates }) {
    const source = { context: { container }, config: { templates } };
    const resolved = await SmsChannel.prototype.resolveUsers.call(source, ids);
    return Object.fromEntries(resolved);
  },
  channels: () => ({ channels: call('channels') }),
  authentication: {
    optional: requireSignInSession,
    clientAddress: (_request, address) => address,
    isScopedSession: () => call('session').scoped,
  },
  register(container) {
    container.instance(cachingToken, { getCounter({ namespace }) {
      if (namespace !== 'verification-send') throw new Error('Invalid verification counter');
      return { increment(key, amount, ttl) {
        if (amount !== 1) throw new Error('Invalid verification increment');
        return call('increment', { key, ttl });
      } };
    } });
    container.instance(secretsServiceToken, { keyring });
    container.instance(loggingToken, { getLogger: () => ({ info: event => call('audit', event) }) });
    container.instance(notificationServiceToken, { async sendTransient(request) {
      return [{ status: call('send', request) ? 'accepted' : 'rejected' }];
    } });
  },
});
