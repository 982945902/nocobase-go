export function noticeChannels(registry, call, send) {
  for (const definition of call('channel.types', {})) {
    const { type, typeLabel, contributor, fields, addable, settings, reachesUsers } = definition;
    const channel = (operation, config, data = {}) =>
      call(`channel.${operation}`, { type, config, ...data });
    const pushText = (key, defaultValue) => ({ ns: contributor, key, defaultValue });
    const runtimeSettings = type === 'web-push' ? {
      key: 'push',
      title: pushText('settings.title', 'Browser push'),
      fields: [
        { key: 'push.privateKey', label: pushText('summary.privateKey', 'VAPID private key'), input: 'secret', generate: 'p256PrivateKey' },
        { key: 'push.contact', label: pushText('summary.contact', 'Contact'), input: 'text', placeholder: 'mailto:ops@example.org' },
      ],
    } : settings;

    class HostChannel {
      static type = type;
      static label = typeLabel;
      static contributor = contributor;
      static fields = fields?.length ? fields : undefined;
      static legacy = addable === false && Boolean(fields?.length);
      static settings = runtimeSettings;
      static settingsEntry = type === 'email' ? {
        section: 'mailers',
        reference: 'mailer',
        defaultKey: 'default',
        defaultField: 'default',
        usedBy: (_config, entry) => channel('settings', {}, { entry }),
      } : undefined;

      static validateConfig(config) {
        channel('validateConfig', config);
      }

      static summarize(config) {
        return channel('summary', config);
      }

      constructor({ channelName }, config) {
        this.channelName = channelName;
        this.config = config;
        if (type === 'in-app') this.capabilities = { idempotency: { supported: true } };
        if (type === 'resend' || (type === 'email' && channel('resendIdempotency', config, { channelName }))) {
          this.capabilities = { idempotency: { supported: true, retentionMs: 86_400_000 } };
        }
        if (reachesUsers) {
          this.resolveUsers = async (userIds) => new Map(Object.entries(
            channel('resolveUsers', config, { channelName, userIds }) ?? {},
          ));
        }
      }

      validateMessage(message) {
        return channel('validateMessage', this.config, { channelName: this.channelName, message });
      }

      compose(content, recipients) {
        return channel('compose', this.config, { channelName: this.channelName, content, recipients });
      }

      diagnose() {
        return channel('diagnose', this.config, { channelName: this.channelName });
      }

      async prepare({ message }) {
        // The transport opens the persisted snapshot on the host after the attempt starts.
        return message;
      }

      async send({ deliveryId, notificationId, attemptId, deadline }) {
        return await send({ deliveryId, notificationId, attemptId, deadline,
          channelName: this.channelName, providerType: type });
      }
    }
    if (type === 'web-push' || type === 'sms') {
      HostChannel.prototype.recipientKey = (recipient) =>
        type === 'web-push' ? recipient.id : recipient.phone;
    }
    if (!reachesUsers && definition.channelType !== 'im') {
      delete HostChannel.prototype.compose;
    }
    registry.registerChannelType(HostChannel);
  }
  return registry;
}
