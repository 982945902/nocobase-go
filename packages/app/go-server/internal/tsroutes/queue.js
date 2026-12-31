import { createServiceToken } from '@nocobase/service-provider';

export const queueServiceToken = createServiceToken('queue');

const handlers = new Map();
const call = (method, payload) => {
  const result = __nocobaseHost('queue.' + method, payload);
  if (Object.hasOwn(result, 'error')) throw new Error(result.error);
  return result.value;
};

export const queueService = Object.freeze({
  manager(queue, key) {
    return { async configure(options) { call('configure', { queue, key, options }); } };
  },
  producer(queue, key) {
    async function publishMany(entries, { jobIdProducer, ...options } = {}) {
      const jobs = entries.map(({ channel, message }) => {
        if (message === undefined) throw new Error('a queue message must serialize to JSON');
        const jobId = jobIdProducer === undefined ? undefined : jobIdProducer(queue, channel, message);
        if (jobIdProducer !== undefined && typeof jobId !== 'string') throw new Error('a queue job ID must be a string');
        return { channel, message, jobId };
      });
      return call('publishMany', { queue, key, entries: jobs, options });
    }
    return {
      async publish(channel, message, options) {
        const [receipt] = await publishMany([{ channel, message }], options);
        return receipt;
      },
      publishMany,
    };
  },
  consumer(queue, key) {
    return {
      consume(handler) {
        if (typeof handler !== 'function') throw new Error('a queue handler must be a function');
        const id = call('consume', { queue, key });
        handlers.set(id, handler);
        return async () => {
          if (!handlers.delete(id)) return;
          call('unregister', { id });
        };
      },
    };
  },
});

export function withChannel(channels, handler) {
  const accepted = new Set(typeof channels === 'string' ? [channels] : channels);
  return async (channel, message, signal) => {
    if (accepted.has(channel)) await handler(channel, message, signal);
  };
}

export async function dispatchQueue({ id, channel, message }) {
  const handler = handlers.get(id);
  if (!handler) return null;
  const cancellation = () => call('cancellation', {}) ?? undefined;
  const signal = Object.freeze({
    get aborted() { return cancellation() !== undefined; },
    get reason() {
      const reason = cancellation();
      return reason === undefined ? undefined : new Error(reason);
    },
    throwIfAborted() {
      const reason = this.reason;
      if (reason !== undefined) throw reason;
    },
  });
  signal.throwIfAborted();
  await handler(channel, message, signal);
  return null;
}
