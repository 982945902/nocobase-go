import { createServiceToken } from '@nocobase/service-provider';

export const realtimeServiceToken = createServiceToken('@nocobase/app/realtime-service');
const subscriptions = new Map();
const policies = new Map();
const pending = new Map();
const timers = new Map();
const topicParsers = new Map();
let nextID = 0;

function call(method, payload = {}) {
  const result = __nocobaseHost(method, payload);
  if (Object.hasOwn(result, 'error')) throw new Error(result.error);
  return result.value;
}

function define(topic, options, family) {
  const { audience = 'public', authenticated, delivery, authorize, parsePayload } = options;
  if (authorize !== undefined && typeof authorize !== 'function') throw new TypeError('expected a realtime authorization callback');
  if (parsePayload !== undefined && typeof parsePayload !== 'function') throw new TypeError('expected a realtime payload parser');
  const id = ++nextID;
  call('realtime.define', { id, topic, audience, authenticated, delivery, family, authorize: !!authorize });
  if (authorize) policies.set(id, authorize);
  if (parsePayload) topicParsers.set(id, parsePayload);
  let closed = false;
  const close = () => {
    if (closed) return;
    call('realtime.close', { id });
    closed = true;
    policies.delete(id);
    topicParsers.delete(id);
  };
  const parsed = (value) => parsePayload ? parsePayload(value) : value;
  if (family) return Object.freeze({
    pattern: topic, close,
    topic: (params) => call('realtime.familyTopic', { id, params }),
    async publish(params, payload) { return call('realtime.publish', { id, params, payload: parsed(payload) }); },
  });
  const handle = audience === 'user'
    ? { async publishFor(userId, payload) { return call('realtime.publish', { id, userId, payload: parsed(payload) }); } }
    : { async publish(payload) { return call('realtime.publish', { id, payload: parsed(payload) }); } };
  return Object.freeze({ name: topic, audience, close, ...handle });
}

export const realtimeService = Object.freeze({
  defineTopic: (topic, options) => define(topic, options, false),
  registerTopic: (topic, options) => define(topic, options, false).close,
  defineTopicFamily: (pattern, options) => define(pattern, options, true),
  async publish(topic, payload, { userId } = {}) {
    const id = call('realtime.resolve', { topic });
    const parse = topicParsers.get(id);
    return call('realtime.publish', { id, topic, userId, payload: parse ? parse(payload) : payload });
  },
  async disconnectUser(userId) { return call('realtime.disconnectUser', { userId }); },
  async disconnectSession(sessionId) { return call('realtime.disconnectSession', { sessionId }); },
  async setup() { call('realtime.setup'); },
  async flush() { await call('realtime.flush'); },
  diagnostics: () => call('realtime.diagnostics'),
  subscriptionCount: (topic) => call('realtime.count', { topic }),
  onTopicSubscriptionChange(topic, listener) {
    if (typeof listener !== 'function') throw new TypeError('expected a realtime subscription listener');
    const id = ++nextID;
    call('realtime.listen', { id, topic });
    subscriptions.set(id, listener);
    return () => {
      if (subscriptions.delete(id)) call('realtime.unlisten', { id });
    };
  },
});

function setTimer(repeat, callback, delay, args) {
  if (typeof callback !== 'function') throw new TypeError('expected a timer callback');
  const id = ++nextID;
  call('runtime.setTimer', { id, repeat, delay: Number(delay) || 0 });
  timers.set(id, { repeat, callback: () => callback(...args) });
  const handle = Object.freeze({ unref: () => handle, ref: () => handle, valueOf: () => id });
  return handle;
}
function clearTimer(handle) {
  const id = Number(handle);
  if (timers.delete(id)) call('runtime.clearTimer', { id });
}
export function installTimers() {
  globalThis.setTimeout = (callback, delay, ...args) => setTimer(false, callback, delay, args);
  globalThis.setInterval = (callback, delay, ...args) => setTimer(true, callback, delay, args);
  globalThis.clearTimeout = globalThis.clearInterval = clearTimer;
}
export function randomUUID() { return call('runtime.randomUUID'); }

export async function dispatchCallback({ kind, id, topic, params, userId, sessionId, ticket }) {
  switch (kind) {
    case 'abort':
      pending.get(ticket)?.();
      break;
    case 'authorize': {
      const principal = userId ? Object.freeze(sessionId ? { userId, sessionId } : { userId }) : undefined;
      const controller = new AbortController();
      const { signal } = controller;
      let cancelled = false;
      const abort = () => {
        if (!pending.delete(ticket)) return;
        cancelled = true;
        controller.abort();
      };
      const check = () => {
        if (pending.has(ticket) && call('realtime.cancelled', { ticket })) abort();
        return cancelled;
      };
      const finish = (allowed, failed) => {
        if (check() || !pending.delete(ticket)) return;
        call('realtime.complete', { ticket, allowed: allowed === true, failed });
      };
      Object.defineProperty(signal, 'aborted', { get: check });
      Object.defineProperty(signal, 'throwIfAborted', { value() { if (check()) throw signal.reason; } });
      pending.set(ticket, abort);
      if (!check()) {
        Promise.resolve().then(() => policies.get(id)?.({ topic, params: Object.freeze(params ?? {}), principal, signal }))
          .then(value => finish(value, false), () => finish(false, true));
      }
      break;
    }
    case 'subscription': {
      const listener = subscriptions.get(id);
      if (listener) await listener(realtimeService.subscriptionCount(topic));
      break;
    }
    case 'timer': {
      const timer = timers.get(id);
      if (timer && !timer.repeat) timers.delete(id);
      await timer?.callback();
      break;
    }
  }
  return null;
}
