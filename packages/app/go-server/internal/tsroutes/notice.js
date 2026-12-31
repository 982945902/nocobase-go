import { ApiError, installNotice } from 'nocobase-tsroutes:bridge';
import { notificationQuery } from 'nocobase-tsroutes:notice_query';
import { notificationSettings } from 'nocobase-tsroutes:notice_settings';
import { noticeChannels } from 'nocobase-tsroutes:notice_channels';
import { noticeKinds } from 'nocobase-tsroutes:notice_kinds';
import { notificationExtensionRegistryToken } from './tokens.js';
import { notificationTemplateRegistryToken } from './templates.js';
import { loggingToken } from '@nocobase/app-server/logging';

import { userAdministrationServiceToken } from '@nocobase/app-plugin-authentication';
let active, settings, handler, setup, inspecting;
const suspended = new Map();
function call(method, payload = {}) {
  const result = __nocobaseHost('notice.' + method, payload);
  if (Object.hasOwn(result, 'error')) throw new Error('Notification host rejected ' + method);
  const value = result.value;
  if (method === 'query' && value?.uniqueConflict) throw Object.assign(new Error('Unique constraint'), { code: '23505' });
  if (method.startsWith('config.') && value?.problem) throw new ApiError({...value.problem, httpStatus:value.problem.code});
  return value;
}
function pause(method, payload) {
  const output = active();
  if (!output) throw new Error('Missing notification invocation');
  const id = call(method, payload);
  return new Promise((resolve, reject) => suspended.set(id, { output, resolve, reject }));
}
export const sleep = milliseconds => pause('sleep', { milliseconds });
const query = notificationQuery(call);
async function transaction(run, nested) {
  call(nested ? 'tx.savepoint' : 'tx.begin');
  let result;
  try {
    result = await run({query, transaction: next => transaction(next, true)});
  } catch (error) {
    call(nested ? 'tx.undo' : 'tx.abort');
    throw error;
  }
  call(nested ? 'tx.release' : 'tx.commit');
  return result;
}
const executor = {
  registerJob(job) {
    if (job.jobName !== 'notification.delivery' || handler && handler !== job) throw new Error('Unexpected notification job');
    handler = job;
  },
  async setup() {
    if (!handler) throw new Error('No notification delivery job');
    call('setup');
    setup = true;
  },
  async addJob(job) {
    if (!setup || !(job instanceof handler)) throw new Error('Inactive delivery queue');
    return call('enqueue', job.payload);
  },
  async shutdown() { setup = false; handler = undefined; },
};
export function describeAudit(spec) {
  if (spec !== false && (spec?.resource !== 'settings:notification' || spec.action !== 'update' || spec.captureBody !== false)) throw new Error('Invalid notification audit');
  return async function notificationAudit(ctx, next) {
    if (spec && !ctx.req.param('kindId')) throw new Error('Missing notification kind');
    await next();
  };
}
installNotice({
  database: { query: () => query, transaction: run => transaction(run, false) },
  jobs: { getJobExecutor(scope, name) {
    if (scope !== '@nocobase/app-plugin-notification' || name !== settings.get('notification.jobs')) throw new Error('Invalid delivery queue');
    return executor;
  } },
  register(container, output, inspect) {
    active = output;
    inspecting = inspect;
    container.instance(userAdministrationServiceToken, { list: ({userIds}) => call('recipients', {userIds}) });
    container.instance(loggingToken, {getLogger: () => globalThis.console});
  },
  configure(base) {
    settings = notificationSettings(call, base);
    if (!inspecting) settings.refresh();
    return settings;
  },
  bind(container) {
    if (inspecting) return;
    noticeChannels(container.resolve(notificationExtensionRegistryToken), call, payload => pause('submit', payload));
    noticeKinds(container.resolve(notificationTemplateRegistryToken), call);
  },
  refresh() { if (!inspecting) settings.refresh(); },
  actor(endpoint) { return endpoint.path === '/notifications/preferences' ? {email:call('actor')} : {}; },
  async deliver(id) {
    if (!setup || !handler) throw new Error('Notification delivery job inactive');
    settings.refresh();
    await new handler({deliveryId:id}).execute();
  },
  resume({ id, failed, value }) {
    const item = suspended.get(id);
    if (!item) throw new Error('Expired notification continuation');
    suspended.delete(id);
    if (failed) item.reject(new Error('Notification operation interrupted'));
    else item.resolve(value);
    return item.output;
  },
});