import { createServiceToken } from '@nocobase/service-provider';
import { NotificationTemplateRegistry, notificationTemplateRegistryToken } from '@nocobase/app-plugin-notification/server';
import { installNotifications } from 'nocobase-tsroutes:bridge';

export { notificationTemplateRegistryToken, notificationTemplateRegistryToken as notificationKindRegistryToken };
export const notificationServiceToken = createServiceToken('@nocobase/app-plugin-notification/service');
const registry = new NotificationTemplateRegistry();
const listeners = new Map();

function call(method, payload) {
  const result = __nocobaseHost('notification.' + method, payload);
  if (Object.hasOwn(result, 'error')) throw new Error(result.error);
  return result.value;
}

// Match the upstream canonical notify request without converting the data passed to kind.render.
function canonical(value, path) {
  if (value === null || typeof value === 'string' || typeof value === 'boolean') return value;
  if (typeof value === 'number' && Number.isFinite(value)) return value;
  if (value instanceof Date && !Number.isNaN(value.getTime())) return { $date: value.toISOString() };
  if (Array.isArray(value)) return value.map((item, index) => canonical(item, `${path}[${index}]`));
  if (typeof value === 'object' && (Object.getPrototypeOf(value) === Object.prototype || Object.getPrototypeOf(value) === null)) {
    const entries = Object.keys(value).filter(key => value[key] !== undefined).sort()
      .map(key => [key, canonical(value[key], `${path}.${key}`)]);
    const record = Object.fromEntries(entries);
    return entries.some(([key]) => key.startsWith('$')) ? { $object: record } : record;
  }
  throw new TypeError(`Notification ${path} holds a value notify() cannot compare for idempotency: use JSON values or valid Dates.`);
}

function validateKey(key) {
  if (typeof key !== 'string' || !key || key !== key.trim()) throw new Error('Notification idempotencyKey must be a non-empty trimmed string.');
  if (key.length > 191) throw new Error('Notification idempotencyKey must not exceed 191 characters.');
}

function sourceDetails(source) {
  if (source.label !== undefined) {
    if (typeof source.label !== 'string' || !source.label.trim() || source.label.trim().length > 191) {
      throw new Error('Notification source label must be a non-empty string of at most 191 characters.');
    }
    source = { ...source, label: source.label.trim() };
  }
  if (source.path !== undefined && (typeof source.path !== 'string' || source.path.length > 2000 || !source.path.startsWith('/') || source.path.startsWith('//') || /[\\\x00-\x20\x7f]/.test(source.path))) {
    throw new Error('Notification source path must be a route path of this application, such as /orders/1.');
  }
  return source;
}

function sendFingerprint(value, path, dates) {
  if (value instanceof Date) {
    dates.push(path);
    return value.toJSON();
  }
  if (Array.isArray(value)) return value.map((item, i) => sendFingerprint(item, [...path, String(i)], dates));
  if (value === null || typeof value !== 'object') return value;
  return Object.fromEntries(Object.keys(value).sort().map(key => [key, sendFingerprint(value[key], [...path, key], dates)]));
}

function validatedFields(provider, message) {
  if (provider !== 'in-app' || !message || typeof message !== 'object' || Array.isArray(message)) return message;
  const { actionUrl, target, source, ...fields } = message;
  if (target != null) {
    fields.target = target.type === 'route' ? { type: 'route', path: target.path } : { type: target.type, url: target.url };
  }
  if (source !== undefined) fields.source = { type: source?.type, id: source?.id };
  return fields;
}

async function send(input) {
  const { idempotencyKey, source = { type: 'application' }, kind, messages } = input;
  validateKey(idempotencyKey);
  if (!source || typeof source.type !== 'string' || !source.type.trim() || (source.referenceId !== undefined && typeof source.referenceId !== 'string')) {
    throw new Error('Notification source requires a type and an optional string referenceId.');
  }
  const details = sourceDetails(source);
  if (!messages || typeof messages !== 'object' || Array.isArray(messages)) throw new Error('Notification messages must be a Channel-to-message map.');
  if (kind !== undefined && (typeof kind !== 'string' || !kind.trim() || kind.length > 200)) throw new Error('Notification kind must be a non-empty string.');
  for (const key of ['to', 'channels', 'content', 'routing', 'channelOverrides']) {
    if (key in input) throw new Error(`Unsupported notification send property "${key}".`);
  }
  const channels = Object.keys(messages);
  if (!channels.length) throw new Error('At least one notification message is required.');
  const dates = [];
  const providers = call('sendProviders', {});
  const validated = Object.fromEntries(channels.map(name => [name, validatedFields(providers?.[name], messages[name])]));
  const body = sendFingerprint({ kind, source: { type: source.type, referenceId: source.referenceId }, messages: validated }, [], dates);
  if (dates.length) body.$dates = dates;
  const result = call('send', { idempotencyKey, channels, label: details.label, path: details.path, canonical: JSON.stringify(body) });
  if (result.unavailable) throw Object.assign(new Error(result.unavailable), {
    name: 'NotificationTransportUnavailableError', code: 'NOTIFICATION_TRANSPORT_UNAVAILABLE',
  });
  if (result.conflict) throw Object.assign(new Error(`Notification idempotency key "${idempotencyKey}" was already used with a different request.`), {
    name: 'NotificationIdempotencyConflictError', code: 'IDEMPOTENCY_KEY_CONFLICT', idempotencyKey,
  });
  return result;
}
async function notify(id, input) {
  const kind = registry.kind(id);
  if (!kind) throw new Error('Notification kind is not registered: ' + id);
  if (!Array.isArray(input?.to)) throw new Error('Notification to must list application user ids.');
  const to = [...new Set(input.to)];
  if (to.some(id => typeof id !== 'string' || !id.trim() || id !== id.trim())) {
    throw new Error('Notification to must list application user ids.');
  }
  const { data, target, channelTypes, idempotencyKey } = input;
  if (kind.channelSelection === 'sender' && channelTypes === undefined) throw new Error('A sender-managed notification requires channelTypes.');
  if (kind.channelSelection !== 'sender' && channelTypes !== undefined) throw new Error('Only a sender-managed notification accepts channelTypes.');
  if (channelTypes !== undefined && (!Array.isArray(channelTypes) || Array.from(channelTypes).some(type => !kind.policies.some(policy => policy.type === type)))) {
    throw new Error('Notification channelTypes must list channel types declared by the kind.');
  }
  if (idempotencyKey !== undefined) validateKey(idempotencyKey);
  const source = sourceDetails(input.source ?? { type: kind.view.contributor.slice(0, 100) });
  const request = JSON.stringify(canonical({ kind: id, to: [...to].sort(), channelTypes: channelTypes && [...new Set(channelTypes)].sort(), data: data ?? {}, target, source }, 'notify'));
  const { handle, groups, targetUrl, replay } = call('plan', { id, request, to, idempotencyKey });
  if (replay !== undefined) return replay;
  const rendered = [];
  try {
    for (const { channelType, locale } of groups) {
      rendered.push(await kind.render(locale, data ?? {}, { channelType, targetUrl }));
    }
  } catch (error) {
    call('discard', { id, handle });
    throw error;
  }
  return call('dispatch', { id, handle, rendered });
}

installNotifications({
  register(container) {
    container.instance(notificationTemplateRegistryToken, registry);
    container.instance(notificationServiceToken, Object.freeze({
      notify, send,
      onStatusChanged(filter, listener) {
        if (!filter.notificationId && !filter.idempotencyKey) {
          throw new Error('Notification status subscription requires notificationId or idempotencyKey.');
        }
        if (filter.idempotencyKey) validateKey(filter.idempotencyKey);
        const handle = call('subscribe', { notificationId: filter.notificationId, idempotencyKey: filter.idempotencyKey });
        listeners.set(handle, listener);
        return () => { if (listeners.delete(handle)) call('unsubscribe', { handle }); };
      },
      async getNotification(id) { return call('status', { id }) ?? undefined; },
      async getByIdempotencyKey(key) { validateKey(key); return call('status', { key }) ?? undefined; },
      async retryDelivery(input) {
        try { return call('retry', input); }
        catch (error) {
          throw Object.assign(error, { name: 'NotificationDeliveryRetryError', code: 'NOTIFICATION_DELIVERY_RETRY_NOT_ALLOWED', deliveryId: input.deliveryId });
        }
      },
      async sendTransient({ channel, message }) { return call('transient', { channel, message }); },
    }));
  },
  boot() {
    return registry.list().map(view => {
      const kind = registry.kind(view.id);
      if (!kind) throw new Error('Unsupported notification policy for ' + view.id);
      const { variables, ...metadata } = view;
      const channels = Object.fromEntries(kind.policies.map(({ type, policy }) => [type, policy]));
      return { ...metadata, variableMetadata: variables, channels, channelSelection: kind.channelSelection,
        policyOrder: kind.policies.map(({ type }) => type) };
    });
  },
  async status({ handle, event }) {
    const listener = listeners.get(handle);
    if (listener) await listener(event);
    return null;
  },
  async template({ id, locale, channelType, draft, overrides, revision, actor }) {
    if (overrides !== undefined) {
      return { status: await registry.saveTemplate(id, locale, overrides, revision, { userId: actor }, channelType) };
    }
    try {
      return { preview: await registry.preview(id, locale, draft, channelType) };
    } catch (error) {
      if (error?.name === 'NotificationTemplateInvalidError') return { status: 'invalid' };
      throw error;
    }
  },
});
