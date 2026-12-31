import { createServiceToken } from '@nocobase/service-provider';
import { decode, encode } from 'nocobase-tsroutes:binary';
import { installRepositoryInput, installWorkflowDatabase } from '@nocobase/db';
import { buildFilter, buildSelect, buildSort } from '@nocobase/repository-input';

export const loggingToken = createServiceToken('logging');

function call(method, payload) {
  const result = __nocobaseHost('workflow.' + method, payload);
  if (Object.hasOwn(result, 'error')) throw new Error(result.error);
  return result.value;
}

function digest(algorithm, key) {
  if (algorithm !== 'sha256' || (key !== undefined && typeof key !== 'string')) throw new TypeError('Unsupported workflow digest');
  let data = '';
  return {
    update(value) {
      if (typeof value !== 'string' || data === undefined) throw new TypeError('Expected digest text');
      data += value;
      return this;
    },
    digest(format) {
      if (format !== 'hex' || data === undefined) throw new TypeError('Expected hexadecimal digest');
      const result = call('digest', { data, key });
      data = undefined;
      return result;
    },
  };
}
export const createHash = algorithm => digest(algorithm);
export const createHmac = (algorithm, key) => digest(algorithm, key);
export const timingSafeEqual = (a, b) => call('equal', { a: encode(a), b: encode(b) });
export async function delay(milliseconds) { call('delay', { milliseconds }); }

// Lifecycle executes transactions and nested savepoints serially in one VM invocation.
export class AsyncLocalStorage {
  getStore() { return this.current; }
  async run(store, work, ...args) {
    const parent = this.current;
    this.current = store;
    try { return await work(...args); }
    finally { this.current = parent; }
  }
}

class Controller {
  constructor() {
    const listeners = new Set();
    let aborted = false, reason;
    const signal = Object.freeze({
      get aborted() { return aborted; }, get reason() { return reason; },
      throwIfAborted() { if (aborted) throw reason; },
      addEventListener(type, fn) { if (type === 'abort' && !aborted) listeners.add(fn); },
      removeEventListener(type, fn) { if (type === 'abort') listeners.delete(fn); },
    });
    this.signal = signal;
    this.abort = (error = Object.assign(new Error('Aborted'), { name: 'AbortError' })) => {
      if (aborted) return;
      aborted = true;
      reason = error;
      for (const fn of listeners) fn.call(signal, { type: 'abort', target: signal });
      listeners.clear();
    };
  }
}

export function installWorkflow(container) {
  installRepositoryInput({ buildFilter, buildSelect, buildSort });
  installWorkflowDatabase();
  container.instance(loggingToken, Object.freeze({ getLogger: () => globalThis.console }));
  globalThis.AbortController ??= Controller;
  globalThis.structuredClone ??= value => value === undefined ? undefined : JSON.parse(JSON.stringify(value));
  globalThis.TextEncoder ??= class { encode(text) { return decode(call('utf8', { text })); } };
  globalThis.Buffer ??= Object.freeze({
    byteLength: text => new TextEncoder().encode(text).length,
    from(text, encoding) {
      if (encoding !== 'hex' || typeof text !== 'string') throw new TypeError('Expected hexadecimal bytes');
      const bytes = [];
      for (let i = 0; i + 1 < text.length; i += 2) {
        const pair = text.slice(i, i + 2);
        if (!/^[a-fA-F0-9]{2}$/.test(pair)) break;
        bytes.push(parseInt(pair, 16));
      }
      return new Uint8Array(bytes);
    },
  });
}
