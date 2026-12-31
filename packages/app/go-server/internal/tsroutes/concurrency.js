import { concurrencyServiceToken } from './tokens.js';
import { createSynchronousExecutor } from './executor.js';
import { ConcurrentAcquireError, ConcurrentConfigurationError, ConcurrentReleaseError } from '@nocobase/concurrency';
import { validateLockCreation } from './mutex/lock.js';
import { startAcquire } from './acquire.js';
import { ManagedLeaseRegistry } from './leases.js';
import { randomUUID } from 'nocobase-tsroutes:realtime';
import { installConcurrency } from 'nocobase-tsroutes:bridge';

function call(method, data, Failure = ConcurrentConfigurationError) {
  const result = __nocobaseHost('concurrency.' + method, data);
  if (Object.hasOwn(result, 'error')) throw new Failure(result.error);
  return result.value;
}
function manager(id) {
  async function createLock(name, options) {
    validateLockCreation(name, options);
    const ttl = options?.ttl ?? 0;
    async function acquire(timeout, opts) {
      if (opts !== undefined && (!opts || typeof opts !== 'object' || Array.isArray(opts) ||
          ![null, Object.prototype].includes(Object.getPrototypeOf(opts)) || Reflect.ownKeys(opts).some(key => key !== 'signal'))) {
        throw new ConcurrentConfigurationError('Invalid concurrency options.');
      }
      if (opts?.signal !== undefined && !(opts.signal instanceof AbortSignal)) throw new ConcurrentConfigurationError('Expected an AbortSignal.');
      if (timeout !== undefined && (!Number.isInteger(timeout) || timeout < 0 || timeout > 2147483647)) throw new ConcurrentConfigurationError('Invalid lock duration.');
      const signal = opts?.signal ?? new AbortController().signal;
      return startAcquire(new ManagedLeaseRegistry(), { signal, async acquire() {
        const payload = { id, name, ttl, timeout };
        let lease;
        if (opts?.signal && timeout !== 0) {
          const ticket = randomUUID();
          const cancel = () => call('cancel', { ticket });
          const waiting = call('acquire', { ...payload, ticket }, ConcurrentAcquireError);
          if (typeof waiting === 'string') lease = waiting;
          else {
            signal.addEventListener('abort', cancel, { once: true });
            try {
              await waiting;
              lease = call('result', { ticket }, ConcurrentAcquireError);
            } catch (error) {
              throw new ConcurrentAcquireError(String(error));
            } finally {
              signal.removeEventListener('abort', cancel);
            }
          }
        } else lease = call('acquire', payload, ConcurrentAcquireError);
        if (lease) return async () => { call('release', { lease }, ConcurrentReleaseError); };
      } }).result;
    }
    return Object.freeze({ lock: opts => acquire(undefined, opts), tryLock: (ms = 0, opts) => acquire(ms, opts) });
  }
  return Object.freeze({ createLock, async createSynchronous(name, opts) {
    return createSynchronousExecutor(await createLock(name, opts));
  } });
}

// Only the stock provider can start or stop a physical backend.
const handles = new WeakMap();
export class NativeInstance {
  constructor(entry) {
    this.entry = entry;
    this.manager = Object.freeze({
      createLock: (...args) => this.active.createLock(...args),
      createSynchronous: (...args) => this.active.createSynchronous(...args),
    });
  }
  async start() {
    this.id = call('start', this.entry);
    this.active = manager(this.id);
    handles.set(this.manager, this.id);
  }
  async shutdown() {
    if (this.id) call('stop', { id: this.id });
    this.id = undefined;
    this.active = undefined;
  }
}
installConcurrency({
  bind(container) {
    const managers = new Map();
    container.instance(concurrencyServiceToken, Object.freeze({
      describe: () => call('select', { describe: true }),
      async getManager(key) {
        if (key !== undefined && (typeof key !== 'string' || !key)) throw new ConcurrentConfigurationError('Invalid manager name.');
        const id = call('select', { key });
        if (!managers.has(id)) managers.set(id, manager(id));
        return managers.get(id);
      },
    }));
  },
  register(container, adapters) {
    const service = container.resolve(concurrencyServiceToken);
    for (const adapter of adapters) {
      service.registerImplementation(adapter, {
        sharing: 'shared',
        validate(entry) {
          if (entry.adapter !== adapter || !entry.namespace) throw new ConcurrentConfigurationError('Invalid database backend.');
        },
        create: entry => new NativeInstance(entry),
      });
    }
  },
  async select(container, { key, describe }) {
    const service = container.resolve(concurrencyServiceToken);
    if (describe) return service.describe();
    const id = handles.get(await service.getManager(key));
    if (!id) throw new ConcurrentAcquireError('Lock backend is not active.');
    return id;
  },
});
