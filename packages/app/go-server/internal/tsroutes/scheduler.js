import { createServiceToken } from '@nocobase/service-provider';
import { installSchedulerDatabase } from '@nocobase/db';
import { loggingToken } from '@nocobase/app-server/logging';
import { installScheduler } from 'nocobase-tsroutes:bridge';
import { schedulerSettings } from 'nocobase-tsroutes:scheduler-settings';

export const managedJobExecutorServiceToken = createServiceToken('@nocobase/app-server/managed-jobs');
const owner = '@nocobase/app-plugin-scheduler';

function call(name, data = {}) {
  const result = __nocobaseHost('scheduler.' + name, data);
  if (Object.hasOwn(result, 'error')) throw new Error('Scheduler backend unavailable');
  return result.value;
}

const audits = new WeakMap();
export function describeAudit({ operationName, resource, target }) {
  const { collection, key } = target({ req: { param: name => ':' + name } });
  const guard = async (context, next) => {
    const actual = target(context);
    if (actual.collection !== collection || actual.key !== (key.startsWith(':') ? context.req.param(key.slice(1)) : key)) {
      throw new Error('Scheduler audit target changed');
    }
    await next();
  };
  audits.set(guard, { operationName, resource, collection, key });
  return guard;
}

// Ask for a finite page of instants. The upstream preview applies the window and run limit.
export const CronExpressionParser = Object.freeze({
  parse(cron, { currentDate = new Date(), tz, endDate }) {
    let index = 0;
    const times = call('cron', { cron, timezone: tz, after: currentDate.toISOString(), count: 3 });
    return {
      hasNext: () => index < times.length && (!endDate || Date.parse(times[index]) <= endDate.getTime()),
      next() {
        const date = new Date(times[index++]);
        return { toDate: () => date };
      },
    };
  },
});

function createScheduler(container, settings, currentOutput) {
  const requests = new WeakMap();
  const pending = new Map();
  function suspend(request, list) {
    const { id, output } = request;
    if (!pending.has(id)) {
      output.schedulerRead = { id, list, queries: [] };
      pending.set(id, request);
    }
    return output.schedulerRead;
  }
  async function begin(id, output, list) {
    const request = { id, output, resolve: [] };
    requests.set(output, request);
    if (list) {
      suspend(request, true);
      request.probes = await new Promise(resolve => request.resolve.push(resolve));
      access.refresh(request.probes.settings);
    }
  }
  function resume(result) {
    const request = pending.get(result.id);
    pending.delete(result.id);
    if (result.cancel) return {};
    if (!request) throw new Error('Unknown scheduler read');
    const { output, resolve } = request;
    const values = output.schedulerRead.list ? [result] : result.values;
    delete output.schedulerRead;
    if (values.length !== resolve.length) throw new Error('Invalid scheduler read results');
    request.resolve = [];
    for (let i = 0; i < values.length; i++) resolve[i](values[i]);
    return output;
  }
  function probe(name, payload) {
    const request = requests.get(currentOutput());
    if (!request) return call(name, payload);
    if (!Object.hasOwn(request.probes, name)) throw new Error('Scheduler backend unavailable');
    return request.probes[name];
  }
  installSchedulerDatabase(spec => {
    const request = requests.get(currentOutput());
    if (!request) return undefined;
    suspend(request, false).queries.push(spec);
    return new Promise(resolve => request.resolve.push(resolve));
  });
  const access = settings.paths ? schedulerSettings(settings) : undefined;
  const executors = new Map();
  let governor, prune;
  function getScheduleExecutor(scope) {
    if (executors.has(scope)) return executors.get(scope);
    let started = false;
    const executor = {
      async addJob(job) {
        if (typeof job.execute === 'function') {
          if (scope !== owner || started || prune || !governor) throw new Error('Invalid scheduler maintenance job');
          const { execute, ...descriptor } = job;
          call('register', { scope, ...descriptor });
          prune = execute;
          return {};
        }
        return call('enable', { scope, name: job.name });
      },
      async setup({ consume = true } = {}) {
        if (consume && scope === owner && !prune) throw new Error('Missing scheduler maintenance job');
        started = true;
      },
      async countJob() { return probe('count', { scope }); },
      async getJob(name) { return call('exists', { scope, name }) ? { name } : undefined; },
      async removeJob(name) { return call('disable', { scope, name }); },
      async triggerNow(name, { jobId }) {
        const queued = call('trigger', { scope, name, jobId });
        return { ...queued, enqueuedAt: new Date(queued.enqueuedAt) };
      },
      async shutdown() {
        started = false;
        executors.delete(scope);
        if (scope === owner) {
          prune = undefined;
          governor.stopHeartbeats();
        }
      },
    };
    executors.set(scope, executor);
    return executor;
  }
  const jobs = {
    attachScheduleGovernor(instance) {
      if (governor) throw new Error('Duplicate scheduler governor');
      governor = instance;
    },
    getScheduleExecutor,
    findScheduleExecutor(scope) {
      if (scope === owner) return executors.get(scope);
      if (this.listRegisteredSchedules().some(entry => entry.scope === scope)) return getScheduleExecutor(scope);
    },
    listRegisteredSchedules: () => call('registered'),
    async describeQueues() { return probe('queues'); },
  };
  container.instance(managedJobExecutorServiceToken, jobs);
  container.instance(loggingToken, { getLogger: () => globalThis.console });
  return {
    ...access, jobs, begin, resume,
    audit: guards => guards?.map(handler => audits.get(handler)).find(Boolean),
    async prune() {
      if (!prune) throw new Error('Scheduler is stopped');
      access.refresh();
      return prune({});
    },
  };
}

installScheduler(createScheduler);
