import { createServiceToken } from '@nocobase/service-provider';
import { transactionConnection, releaseTransactionConnection, transactionHandle } from '@nocobase/db';

export const messageBrokerServiceToken = createServiceToken('@nocobase/app-server/message-broker');
export const ack = () => ({ kind: 'ack' });
export const reject = reason => ({ kind: 'reject', reason });
export const retry = ({ delay } = {}) => delay === undefined ? { kind: 'retry' } : { kind: 'retry', delay };
const consumers = new Map();
let sealed = false;
export function subscriptions() {
  sealed = true;
  return [...consumers.keys()];
}

export const messageBroker = Object.freeze({
  publisher(name) {
    return Object.freeze({ async publish(message, options = {}) {
      const transaction = options.transaction === undefined ? undefined : transactionHandle(options.transaction);
      for (const [key, value] of Object.entries(message.headers ?? {})) {
        if (typeof value !== 'string') throw new TypeError(`Message header "${key}" must be a string.`);
      }
      const timestamp = message.timestamp?.getTime();
      if (timestamp !== undefined && !Number.isFinite(timestamp)) throw new TypeError('Invalid message timestamp');
      const result = __nocobaseHost('broker.publish', { name, message: { ...message, timestamp }, transaction });
      if (Object.hasOwn(result, 'error')) throw new Error(result.error);
      return result.value;
    } });
  },
  subscription(name, { schema, inbox, ...options } = {}) {
    if (inbox !== true || Object.keys(options).length) throw new Error('Expected transactional inbox subscription');
    return Object.freeze({ consume(handler) {
      if (sealed || consumers.has(name) || typeof handler !== 'function') throw new Error('Invalid broker subscription');
      consumers.set(name, { schema, handler });
      return async () => { consumers.delete(name); };
    } });
  },
});

import { decode, encode } from 'nocobase-tsroutes:binary';

export const idGeneratorToken = createServiceToken('@nocobase/snowflake');
const hooks = new Map();
let outbox, inbox, currentTransaction, currentID;
function host(method, payload) {
  const response = __nocobaseHost(method, payload);
  if (Object.hasOwn(response, 'error')) throw new Error(response.error);
  return response.value;
}

export function brokerDatabase(database) {
  return Object.freeze({ ...database,
    transaction(run) {
      if (!currentTransaction) throw new Error('Missing broker delivery transaction');
      return run(currentTransaction);
    },
    repository(table) {
      const repo = database.connection().repository(table);
      if (table !== 'messageBrokerOutbox') return repo;
      return Object.freeze({ ...repo, async findMany(options) {
        const rows = await repo.findMany(options);
        for (const row of rows) row.body = decode(row.body);
        return rows;
      } });
    },
  });
}

export const brokerStore = Object.freeze({
  ...messageBroker,
  registerOutbox(store) {
    if (outbox || sealed) throw new Error('Duplicate outbox registration');
    outbox = store;
  },
  registerInbox(store) {
    if (inbox || sealed) throw new Error('Duplicate inbox registration');
    inbox = store;
  },
  async publishEncoded(name, message) {
    return host('broker.publishEncoded', { name, message: { ...message, body: encode(message.body) } });
  },
});

export const brokerIDs = Object.freeze({ generate() {
  if (!currentID) throw new Error('Missing outbox ID');
  const id = currentID;
  currentID = undefined;
  return id;
} });

export function storesRegistered() { return !!outbox && !!inbox; }

export async function brokerOperation(input, relay) {
  if (input.finish) {
    for (const id of input.finish) {
      const callbacks = hooks.get(id);
      hooks.delete(id);
      if (callbacks && input.committed) for (const callback of callbacks) callback();
    }
    if (input.committed && !input.finish.length) relay.kick();
    return null;
  }
  return withTransaction(async tx => {
    if (input.subscription) {
      currentTransaction = tx;
      try {
        const outcome = await inbox.process(input.subscription, input.messageId, async () => true);
        return !outcome.duplicate && outcome.value;
      } finally { currentTransaction = undefined; }
    }
    const callbacks = [];
    const connection = Object.freeze({ name: tx.name,
      afterCommit(callback) { callbacks.push(callback); },
      repository(table) {
        const repo = tx.repository(table);
        return { createOne({values}) {
          return repo.createOne({ values: { ...values, body: encode(values.body) } });
        } };
      },
    });
    const message = input.message;
    message.timestamp = new Date(message.timestamp);
    message.body = decode(message.body);
    currentID = input.id;
    try { await outbox.enqueue(connection, input.publisher, message); }
    finally { currentID = undefined; }
    if (input.tracked) hooks.set(input.id, callbacks);
    return input.id;
  });
}

async function withTransaction(run) {
  const connection = transactionConnection();
  try { return await run(connection); }
  finally { releaseTransactionConnection(connection); }
}

export async function deliver({ name, message, attempt }) {
  const { schema, handler } = consumers.get(name);
  message.timestamp = new Date(message.timestamp);
  if (schema) {
    try {
      const result = await schema['~standard'].validate(message.body);
      if (result.issues) return reject('The body does not match the schema: ' + result.issues.map(i => i.message).join('; '));
      message.body = result.value;
    } catch (error) { return reject('Schema validation failed: ' + error.message); }
  }
  const result = await withTransaction(transaction => handler(message, { transaction, attempt }));
  if (result === undefined) return ack();
  if (!['ack', 'retry', 'reject'].includes(result?.kind)) throw new TypeError('Invalid message result');
  return result;
}

export async function callExport(container, exports, { token, method, args, transactional }) {
  const key = exports[token];
  if (!Object.hasOwn(exports, token) || !container.has(key)) throw new Error('Unknown plugin service');
  const service = container.resolve(key);
  if (typeof service[method] !== 'function' || method === 'constructor' || Object.hasOwn(Object.prototype, method)) {
    throw new Error('Unknown plugin service method');
  }
  const result = transactional ? await withTransaction(tx => service[method](...args, tx)) : await service[method](...args);
  return result ?? null;
}
