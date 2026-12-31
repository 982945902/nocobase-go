import { realpath } from 'node:fs/promises';
import { cachingToken } from '@nocobase/app-server/caching';
import { defineStandaloneServer } from '@nocobase/app-server/node';
import { resolveAppRuntime, startApplicationInScope } from '@nocobase/app-server/runtime';
import { ServiceProvider } from '@nocobase/service-provider';
import Redis from 'ioredis';
import { createApp } from '../original/server/app.js';
import appRuntime from '../original/server/runtime.js';

function createRedisProvider(config, { name }) {
  const redis = new Redis({ path: config.connection.path, lazyConnect: true, retryStrategy: () => null });
  const keyPrefix = `parity-original:${name}:`;
  return {
    createCache({ namespace, defaultTtl }) {
      const keyFor = (key) => `${keyPrefix}cache:${namespace}:${key}`;
      const decode = (raw) => raw === null ? undefined : JSON.parse(raw);
      const pending = new Map();
      const cache = {
        namespace,
        async get(key) { return decode(await redis.get(keyFor(key))); },
        async getMany(keys) { return keys.length ? (await redis.mget(keys.map(keyFor))).map(decode) : []; },
        async has(key) { return (await redis.exists(keyFor(key))) === 1; },
        async set(key, value, ttl = defaultTtl) {
          const args = ttl > 0 ? ['PX', Math.ceil(ttl)] : [];
          await redis.set(keyFor(key), JSON.stringify(value), ...args);
        },
        async setMany(entries) {
          await Promise.all(entries.map(({ key, value, ttl }) => cache.set(key, value, ttl)));
        },
        async delete(key) { return (await redis.del(keyFor(key))) === 1; },
        async deleteMany(keys) { return keys.length ? redis.del(keys.map(keyFor)) : 0; },
        async take(key) { return decode(await redis.getdel(keyFor(key))); },
        async wrap(key, loader, ttl) {
          const existing = await cache.get(key);
          if (existing !== undefined) return existing;
          let load = pending.get(key);
          if (!load) {
            load = Promise.resolve().then(loader).then(async (value) => {
              await cache.set(key, value, ttl);
              return value;
            }).finally(() => pending.delete(key));
            pending.set(key, load);
          }
          return load;
        },
      };
      return cache;
    },
    createCounter({ namespace }) {
      const keyFor = (key) => `${keyPrefix}counter:${namespace}:${key}`;
      return {
        namespace,
        async get(key) { return Number(await redis.get(keyFor(key))); },
        async increment(key, amount = 1, ttl) {
          return redis.eval(`
            local new = redis.call('EXISTS', KEYS[1]) == 0
            local count = redis.call('INCRBY', KEYS[1], ARGV[1])
            if new and tonumber(ARGV[2]) > 0 then
              redis.call('PEXPIRE', KEYS[1], ARGV[2])
            end
            return count
          `, 1, keyFor(key), amount, Math.ceil(ttl ?? 0));
        },
        async reset(key) { await redis.del(keyFor(key)); },
      };
    },
    createBloomFilter() { throw new Error('Redis Bloom filters are unavailable in this fixture'); },
    async dispose() { redis.disconnect(); },
  };
}

class RedisDriverProvider extends ServiceProvider {
  name = 'parity-redis-driver';

  register() {
    const caching = this.app.container.resolve(cachingToken);
    if (!caching.describe().registered) {
      caching.registerDriver({ name: 'redis', sharing: 'shared', createProvider: createRedisProvider });
    }
    if (caching.describe().sharing !== 'shared') throw new Error('Expected a shared caching provider');
  }
}

const standalone = defineStandaloneServer({
  rootDir: await realpath(new URL('../original/', import.meta.url)),
  appRuntime,
  async createServer(scope) {
    const runtime = await resolveAppRuntime(appRuntime, scope);
    const app = createApp(runtime);
    app.addServiceProvider(RedisDriverProvider);
    return startApplicationInScope(scope, app);
  },
});
standalone.start();
