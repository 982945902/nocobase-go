import { createServiceToken } from '@nocobase/service-provider';

export const jobExecutorServiceToken = createServiceToken('@nocobase/jobs/service');

export class Job {
  constructor(payload) { this.payload = payload; }
}

export class JobInterruptedError extends Error {
  constructor(message = 'The job execution was interrupted.') {
    super(message);
    this.name = 'JobInterruptedError';
  }
}

export class JobHandlerNotRegisteredError extends Error {
  constructor(jobName, jobId) {
    super(`No handler is registered for job "${jobName}" (${jobId}) on this instance.`);
    this.name = 'JobHandlerNotRegisteredError';
    this.jobName = jobName;
    this.jobId = jobId;
  }
}

const executors = new Map();
const subscribers = new Map();
const attempts = new Map();
const message = (error) => error?.message || String(error);

function host(method, payload) {
  if (typeof __nocobaseHost !== 'function') throw new Error('the TS jobs service is unavailable');
  const result = __nocobaseHost('jobs.' + method, payload);
  if (Object.hasOwn(result, 'error')) throw new Error(result.error);
  return result.value;
}

function validatePayload(value, parents = new Set()) {
  if (value === null || ['string', 'boolean'].includes(typeof value) || Number.isFinite(value)) return;
  if (typeof value !== 'object') throw new TypeError('Job payload must contain only finite JSON data.');
  if (parents.has(value)) throw new TypeError('Job payload must not contain cycles.');
  const array = Array.isArray(value);
  const prototype = Object.getPrototypeOf(value);
  if (!array && prototype !== Object.prototype && prototype !== null) throw new TypeError('Job payload must contain plain JSON data.');
  parents.add(value);
  const keys = Reflect.ownKeys(value);
  if (array && keys.length !== value.length + 1) throw new TypeError('Job payload arrays must contain only indexed values.');
  for (const key of keys) {
    if (array && key === 'length') continue;
    const property = Object.getOwnPropertyDescriptor(value, key);
    if (typeof key !== 'string' || !property.enumerable || !Object.hasOwn(property, 'value')) {
      throw new TypeError('Job payload properties must be enumerable string data properties.');
    }
    if (array && (!/^(0|[1-9][0-9]*)$/.test(key) || Number(key) >= value.length)) {
      throw new TypeError('Job payload arrays must contain only indexed values.');
    }
    validatePayload(property.value, parents);
  }
  parents.delete(value);
}

function createExecutor(executor) {
  const byName = new Map();
  const formerName = new WeakMap();
  const instances = new WeakSet();

  function registerJob(jobClass) {
    const name = jobClass?.jobName;
    if (typeof jobClass !== 'function' || !(jobClass.prototype instanceof Job) ||
        typeof jobClass.prototype.execute !== 'function' || jobClass.length > 1 ||
        !Object.hasOwn(jobClass, 'jobName') || typeof name !== 'string' || !name || /[:\s]/u.test(name)) {
      throw new TypeError('A job class must extend Job, declare its own static jobName, and implement execute.');
    }
    if (formerName.has(jobClass) && formerName.get(jobClass) !== name) throw new Error('A registered job class must not change its jobName.');
    const previous = byName.get(name);
    if (previous && previous.jobClass !== jobClass) throw new Error(`A different class is already registered for job "${name}".`);
    host('register', { executor, name });
    if (!previous) byName.set(name, { jobClass, execute: jobClass.prototype.execute });
    formerName.set(jobClass, name);
    return name;
  }

  return {
    api: Object.freeze({
      registerJob(jobClass) { registerJob(jobClass); },
      async addJob(job) {
        if (!(job instanceof Job) || Object.getPrototypeOf(job)?.constructor !== job.constructor) {
          throw new TypeError('addJob() requires a Job instance.');
        }
        validatePayload(job.payload);
        const name = registerJob(job.constructor);
        instances.add(job);
        return receipt(host('add', { executor, name, payload: job.payload }));
      },
      async setup({ consume = true } = {}) {
        if (typeof consume !== 'boolean') throw new TypeError('Job setup consume must be a boolean.');
        host('setup', { executor, consume });
      },
      subscribe(subscriber) {
        if (typeof subscriber !== 'function') throw new TypeError('A job subscriber must be a function.');
        const sub = host('subscribe', { executor });
        subscribers.set(sub, subscriber);
        return () => {
          if (!subscribers.delete(sub)) return;
          host('unsubscribe', { executor, sub });
        };
      },
      async shutdown() { if (executor !== 0) host('shutdown', { executor }); },
    }),
    async execute(job, context) {
      const entry = byName.get(job.jobName);
      if (!entry) throw new JobHandlerNotRegisteredError(job.jobName, job.jobId);
      const { jobClass, execute } = entry;
      if (jobClass.jobName !== job.jobName) throw new Error('A registered job class changed its jobName.');
      const instance = new jobClass(job.payload);
      if (!(instance instanceof Job) || Object.getPrototypeOf(instance) !== jobClass.prototype || instances.has(instance)) {
        throw new TypeError('A job constructor must return a fresh instance of its registered class.');
      }
      instances.add(instance);
      await execute.call(instance, context);
    },
  };
}

export const ScheduleReceiptCode = Object.freeze({
  Upserted: 1000,
  Removed: 2000,
  NotExisted: 3000,
  HandlerRegistered: 4000,
});

export class ScheduleHandlerNotRegisteredError extends Error {
  constructor(jobName) {
    super(`No handler is registered for schedule job "${jobName}" on this instance.`);
    this.name = 'ScheduleHandlerNotRegisteredError';
    this.jobName = jobName;
  }
}

function validateScheduleName(name) {
  if (typeof name !== 'string' || !name || /[:\0]/u.test(name)) {
    throw new TypeError('A schedule job name must be non-empty and contain neither a colon nor a NUL character.');
  }
}

function scheduleOptions(job) {
  const options = job.options ?? {};
  const { every, cron, limit, tz, startDate, endDate, immediately } = options;
  if ((every === undefined) === (cron === undefined)) throw new TypeError('A schedule requires exactly one of cron or every.');
  if (every !== undefined && (!Number.isSafeInteger(every) || every <= 0)) {
    throw new TypeError('Schedule every must be a positive integer of milliseconds.');
  }
  if (cron !== undefined && (typeof cron !== 'string' || !cron.trim())) throw new TypeError('Schedule cron must be a non-empty string.');
  if (limit !== undefined && (!Number.isSafeInteger(limit) || limit <= 0)) throw new TypeError('Schedule limit must be a positive integer.');
  if (tz !== undefined && typeof tz !== 'string') throw new TypeError('Schedule tz must be a string.');
  if (immediately !== undefined && typeof immediately !== 'boolean') throw new TypeError('Schedule immediately must be a boolean.');
  for (const date of [startDate, endDate]) {
    if (date !== undefined && (!(date instanceof Date) || !Number.isFinite(date.getTime()))) {
      throw new TypeError('Schedule startDate and endDate must be valid Dates.');
    }
  }
  if (startDate && endDate && endDate <= startDate) throw new RangeError('Schedule endDate must be later than startDate.');
  if (cron !== undefined && immediately && startDate) throw new Error('Schedule immediately cannot be combined with startDate.');
  for (const key of ['attempts', 'retry', 'retries', 'concurrency', 'timeout', 'enabled']) {
    if (Object.hasOwn(job, key) || Object.hasOwn(options, key)) throw new TypeError(`Unsupported schedule job option ${key}.`);
  }
  return { every, cron, limit, tz, startDate, endDate, immediately };
}

function scheduleReceipt(value) {
  if (value.scheduledAt !== undefined) value.scheduledAt = new Date(value.scheduledAt);
  return value;
}

function scheduleRule(value) {
  if (value === null) return undefined;
  const { options } = value;
  if (options.startDate !== undefined) options.startDate = new Date(options.startDate);
  if (options.endDate !== undefined) options.endDate = new Date(options.endDate);
  if (value.nextRunAt !== undefined) value.nextRunAt = new Date(value.nextRunAt);
  return value;
}

const scheduleHandlers = new Map();
const scheduleSubscribers = new Set();
const scheduleExecutor = Object.freeze({
  async addJob(job, registerOnly = false) {
    validateScheduleName(job?.name);
    if (typeof job.execute !== 'function') throw new TypeError('A schedule job must implement execute.');
    if (typeof registerOnly !== 'boolean') throw new TypeError('Schedule registerOnly must be a boolean.');
    const options = scheduleOptions(job);
    const { name, payload } = job;
    if (payload !== undefined) validatePayload(payload);
    const overlap = job.meta?.overlap;
    if (overlap !== undefined && overlap !== 'skip' && overlap !== 'allow') throw new TypeError('Schedule overlap must be skip or allow.');
    const receipt = host('schedule.add', { name, options, payload, registerOnly, allowOverlap: overlap === 'allow' });
    scheduleHandlers.set(name, job);
    return scheduleReceipt(receipt);
  },
  async removeJob(name) {
    validateScheduleName(name);
    return scheduleReceipt(host('schedule.remove', { name }));
  },
  async countJob() { return host('schedule.count', {}); },
  async listJob(start, end) {
    if (!Number.isSafeInteger(start) || !Number.isSafeInteger(end)) throw new TypeError('Schedule list offsets must be integers.');
    return host('schedule.list', { start, end }).map(scheduleRule);
  },
  async getJob(name) {
    validateScheduleName(name);
    return scheduleRule(host('schedule.read', { name }));
  },
  subscribe(subscriber) {
    if (typeof subscriber !== 'function') throw new TypeError('A schedule subscriber must be a function.');
    scheduleSubscribers.add(subscriber);
    return () => { scheduleSubscribers.delete(subscriber); };
  },
  async setup({ consume = true } = {}) {
    if (typeof consume !== 'boolean') throw new TypeError('Schedule setup consume must be a boolean.');
    host('schedule.setup', { consume });
  },
  async shutdown() { host('schedule.shutdown', {}); },
});

export const jobExecutorService = Object.freeze({
  getJobExecutor(scope, backend) {
    if (typeof scope !== 'string' || (backend !== undefined && typeof backend !== 'string')) {
      throw new TypeError('getJobExecutor requires a scope and an optional backend name.');
    }
    const id = host('get', { scope, backend });
    if (!executors.has(id)) executors.set(id, createExecutor(id));
    return executors.get(id).api;
  },
  getScheduleExecutor(scope, backend) {
    if (typeof scope !== 'string' || (backend !== undefined && typeof backend !== 'string')) {
      throw new TypeError('getScheduleExecutor requires a scope and an optional backend name.');
    }
    host('schedule.get', { scope, backend });
    return scheduleExecutor;
  },
});

function receipt({ jobId, jobName, enqueuedAt }) {
  return { jobId, jobName, enqueuedAt: new Date(enqueuedAt) };
}

function scheduleDates(job) {
  return {
    scheduledAt: new Date(job.scheduledAt),
    runAt: new Date(job.runAt),
    ...(job.nextRunAt !== undefined ? { nextRunAt: new Date(job.nextRunAt) } : {}),
  };
}

function execution(job) {
  const { run } = job;
  const scheduled = job.kind === 'scheduleExecute';
  const reason = scheduled ? new Error('The schedule executor is shutting down.') : new JobInterruptedError();
  if (scheduled) reason.name = 'AbortError';
  const listeners = new Map();
  const aborted = () => host('cancellation', { run });
  const signal = Object.freeze({
    get aborted() { return aborted(); },
    get reason() { return aborted() ? reason : undefined; },
    throwIfAborted() { if (aborted()) throw reason; },
    addEventListener(type, fn, { once = false } = {}) {
      if (type === 'abort' && typeof fn === 'function' && !listeners.has(fn)) listeners.set(fn, once);
    },
    removeEventListener(type, fn) { if (type === 'abort') listeners.delete(fn); },
  });
  const state = {
    timers: new Map(),
    aborted: false,
    result: undefined,
    context: scheduled ? { trigger: job.trigger, jobId: job.jobId, ...scheduleDates(job), signal } : {
      ...receipt(job), runAt: new Date(job.runAt), attempt: job.attempt, signal,
      async reportProgress(progress) {
        if (!Number.isFinite(progress) || progress < 0 || progress > 100) throw new RangeError('Job progress must be a number from 0 to 100.');
        if (state.result) throw new Error('The job attempt has already finished.');
        host('progress', { run, progress });
      },
    },
    notify() {
      if (state.aborted || !aborted()) return;
      state.aborted = true;
      const event = Object.freeze({ type: 'abort', target: signal, currentTarget: signal });
      for (const [fn, once] of [...listeners]) {
        if (once) listeners.delete(fn);
        fn.call(signal, event);
      }
    },
    finish(error) {
      if (aborted() && (error === reason || (scheduled ? error?.name === 'AbortError' : error instanceof JobInterruptedError))) {
        state.result = { state: 'interrupted' };
      } else {
        state.result = {
          state: 'failed', error: message(error),
          ...(scheduled && error instanceof ScheduleHandlerNotRegisteredError ? { reason: 'handler-not-registered' } : {}),
        };
      }
      attempts.delete(run);
    },
  };
  return state;
}

// Referenced job timers resume the attempt. Detached timers use the plugin's
// background timer service so lifecycle backoffs can outlive the attempt.
let timerID = 0;
export function installJobTimers(approvalTimers) {
  const schedule = globalThis.setTimeout;
  const cancel = globalThis.clearTimeout;
  const clearAttemptTimers = new WeakMap();
  globalThis.setTimeout = (fn, delay = 0, ...args) => {
    if (typeof fn !== 'function') throw new TypeError('A job timer callback must be a function.');
    const run = host('active', {});
    const attempt = attempts.get(run);
    const timers = attempt?.timers ?? approvalTimers?.(run);
    if (!timers) return schedule(fn, delay, ...args);
    const at = Date.now() + Math.max(0, Math.min(2147483647, Math.trunc(Number(delay)) || 0));
    const id = ++timerID;
    const callback = () => fn(...args);
    let detached;
    const handle = Object.freeze({
      unref() {
        if (attempt && timers.delete(id)) detached = schedule(callback, Math.max(0, at - Date.now())).unref();
        return handle;
      },
      ref() { return handle; },
      valueOf() { return id; },
    });
    timers.set(id, { at, fn: callback });
    clearAttemptTimers.set(handle, () => {
      timers.delete(id);
      if (detached !== undefined) {
        cancel(detached);
        detached = undefined;
      }
    });
    return handle;
  };
  globalThis.clearTimeout = (handle) => {
    const clear = clearAttemptTimers.get(handle);
    if (clear) clear();
    else {
      if (typeof handle === 'number') {
        const run = host('active', {});
        if ((attempts.get(run)?.timers ?? approvalTimers?.(run))?.delete(handle)) return;
      }
      cancel(handle);
    }
  };
}

function deliverEvent(job) {
  const output = {};
  const event = { ...receipt(job), runAt: new Date(job.runAt), attempt: job.attempt, name: job.name };
  if (job.name === 'JobProgress') event.progress = job.progress;
  if (job.name === 'JobError') {
    event.reason = job.reason;
    event.error = job.reason === 'interrupted' ? new JobInterruptedError()
      : job.reason === 'handler-not-registered' ? new JobHandlerNotRegisteredError(job.jobName, job.jobId)
        : new Error(job.error);
  }
  Promise.resolve().then(() => subscribers.get(job.sub)?.(event)).then(
    () => { output.value = null; },
    (error) => { output.error = message(error); },
  );
  return output;
}

function deliverScheduleEvent(job) {
  const { kind, ...fields } = job;
  const event = { ...fields, ...scheduleDates(job) };
  if (job.name === 'ScheduleError') {
    event.error = job.reason === 'handler-not-registered'
      ? new ScheduleHandlerNotRegisteredError(job.jobName) : new Error(job.error);
  }
  const output = {};
  // Snapshot the set for each firing event and give every subscriber a turn
  // even if an earlier subscriber throws or rejects.
  const subscribers = [...scheduleSubscribers];
  Promise.resolve().then(async () => {
    for (const subscriber of subscribers) {
      try {
        await subscriber(event);
      } catch (error) {
        output.error ??= message(error);
      }
    }
    output.value = null;
  });
  return output;
}

function executeSchedule(job, context) {
  const handler = scheduleHandlers.get(job.jobName);
  if (!handler) throw new ScheduleHandlerNotRegisteredError(job.jobName);
  return handler.execute(context);
}

// The runtime drains promise microtasks before serializing this envelope.
export function dispatchJob(job) {
  if (job.kind === 'event') return deliverEvent(job);
  if (job.kind === 'scheduleEvent') return deliverScheduleEvent(job);
  if (job.kind === 'discard') {
    attempts.delete(job.run);
    return { value: null };
  }
  let state;
  if (job.kind === 'execute' || job.kind === 'scheduleExecute') {
    state = execution(job);
    attempts.set(job.run, state);
    Promise.resolve().then(() => {
      state.context.signal.throwIfAborted();
      return job.kind === 'scheduleExecute' ? executeSchedule(job, state.context)
        : executors.get(job.executor).execute(job, state.context);
    }).then((result) => {
      state.result = { state: 'complete', ...(result ? { result } : {}) };
      attempts.delete(job.run);
    }, state.finish);
  } else {
    state = attempts.get(job.run);
    if (!state || job.kind !== 'resume') return { error: 'No matching TS job continuation.' };
    try {
      state.notify();
      const now = Date.now();
      for (const [id, timer] of [...state.timers]) {
        if (timer.at > now || !state.timers.delete(id)) continue;
        timer.fn();
      }
    } catch (error) {
      state.finish(error);
    }
  }
  return { get value() {
    if (state.result) return state.result;
    let next;
    for (const { at } of state.timers.values()) next = next === undefined ? at : Math.min(at, next);
    return { state: 'pending', next, aborted: state.aborted };
  } };
}
