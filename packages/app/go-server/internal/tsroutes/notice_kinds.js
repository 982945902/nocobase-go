import {
  NotificationTemplateChannelError,
  NotificationTemplateInvalidError,
} from '@nocobase/app-plugin-notification/server';

const bound = new WeakSet();

// Contributors in this VM keep their original definitions and callbacks. The host
// registry supplies the directory and defaults for kinds owned by other runtimes.
export function noticeKinds(registry, call) {
  if (bound.has(registry)) return;
  const list = registry.list.bind(registry);
  const get = registry.get.bind(registry);
  const kind = registry.kind.bind(registry);
  const preview = registry.preview.bind(registry);
  const saveTemplate = registry.saveTemplate.bind(registry);

  registry.list = () => {
    const local = list();
    const ids = new Set(local.map(({ id }) => id));
    return [...local, ...call('kind.list', {}).filter(({ id }) => !ids.has(id))];
  };

  registry.kind = id => {
    const local = kind(id);
    if (local !== undefined) return local;
    const view = registry.get(id);
    if (view?.policies) return { view, policies: view.policies, channelSelection: view.channelSelection };
  };

  registry.get = (id, channelType) => {
    const local = get(id, channelType);
    if (local !== undefined) return local;
    const result = call('kind.get', { id, channelType });
    if (result.status === 'channel') throw new NotificationTemplateChannelError();
    return result.value;
  };

  registry.preview = async (id, locale, draft, channelType) => {
    if (get(id) !== undefined) return preview(id, locale, draft, channelType);
    const result = call('kind.preview', { id, locale, draft, channelType });
    if (result.status === 'channel') throw new NotificationTemplateChannelError();
    if (result.status === 'invalid') throw new NotificationTemplateInvalidError();
    return result.value;
  };

  registry.saveTemplate = async (id, locale, overrides, revision, actor, channelType) => {
    if (get(id) !== undefined) {
      return saveTemplate(id, locale, overrides, revision, actor, channelType);
    }
    const result = call('kind.save', { id, locale, overrides, revision, channelType });
    if (result.status === 'channel') throw new NotificationTemplateChannelError();
    return result.status;
  };
  bound.add(registry);
}
