import { createServiceToken } from '@nocobase/service-provider';
import { createAuthenticatorTypeRegistry } from './authenticators/registry.js';
import { authenticatorConflict } from './authenticators/conflicts.js';
import { installAuthenticatorTypes } from 'nocobase-tsroutes:bridge';

export { defineAuthenticatorVariant } from './authenticators/conflicts.js';
export const authenticatorTypesToken = createServiceToken('@nocobase/app/authentication/authenticator-types');
const registry = createAuthenticatorTypeRegistry();

function describe(plugin, definition, text) {
  const { type, multiple, identityFields, label, test, fields = [] } = definition;
  const rule = plugin.configVariants?.find(v => v.section === 'auth' && v.group === 'authenticators.*' && v.variant === type);
  const descriptions = new Map(fields.map(field => [field.path, field]));
  const paths = new Set([...descriptions.keys(), ...Object.keys(rule?.fields ?? {})]);
  return { type, multiple, identityFields, label: text(label), testable: !!test,
    fields: [...paths].filter(path => path !== 'enabled' && Object.hasOwn(rule?.fields ?? {}, path)).map(path => {
      const spec = rule.fields[path], field = descriptions.get(path);
      const choices = field?.options ?? spec.enum?.filter(value => typeof value === 'string');
      return { path, type: field?.type ?? spec.type ?? 'string', label: text(field?.label) ?? path,
        description: text(field?.description) ?? spec.description, placeholder: field?.placeholder,
        required: field?.required ?? spec.required ?? false, advanced: field?.advanced,
        default: spec.secret ? undefined : spec.default, enum: spec.enum,
        options: choices?.map(option => typeof option === 'string' ? { value: option, label: option } :
          { value: option.value, label: text(option.label) }) };
    }) };
}

async function invoke(plugin, input, translate) {
  const text = value => typeof value === 'string' || value == null ? value :
    translate(value.key, { ns: value.ns, defaultValue: value.defaultValue });
  if (input.action === 'list') return registry.list().map(definition => describe(plugin, definition, text));
  const { action, entry, name, app } = input;
  const definition = registry.get(entry.type);
  if (!definition) throw Error('Authenticator type is no longer registered');
  const context = { name, app };
  if (action === 'hints') {
    try { return definition.callbackHints?.(entry, context).map(({label, value}) => ({ label: text(label), value })) ?? []; }
    catch { return []; }
  }
  if (action === 'check') {
    for (const field of definition.fields ?? []) {
      if (!Object.hasOwn(entry, field.path) || entry[field.path] === '[redacted]') continue;
      const issue = field.validate?.(entry[field.path]);
      if (issue) return { problem: text(issue).replaceAll('{{label}}', text(field.label)) };
    }
    return {};
  }
  if (action === 'build') {
    const problem = authenticatorConflict(definition, new Map(input.accepted ?? []), name, entry);
    if (problem) return { problem };
  }
  const result = definition.build(entry, context);
  if (action === 'test') {
    const { ok, code, message } = await definition.test(entry, context);
    return { ok, code: ok ? undefined : code ?? 'FAILED', message: text(message) };
  }
  if (!result || typeof result !== 'object' || result.then)
    throw Error('Unsupported authenticator result');
  const endpoints = new Map(), ids = new Set();
  const providers = [];
  function provider(kind, id, options) {
    const { name, clientId, clientSecret, authorizationUrl, tokenUrl, userInfoUrl, discoveryUrl, scopes, pkce,
      tokenEndpointAuth, tenantId, disableSignUp, disableImplicitSignUp, ...rest } = options;
    if (Object.keys(rest).some(key => key !== 'providerId') || tokenEndpointAuth && !['none','client_secret_basic','client_secret_post'].includes(tokenEndpointAuth.method))
      throw Error('Unsupported authenticator provider options');
    providers.push({kind, id, name, clientId, secret: clientSecret === '[redacted]', authorizationUrl, tokenUrl, userInfoUrl,
      discoveryUrl, scopes, pkce, tokenEndpointAuthMethod: tokenEndpointAuth?.method, tenantId, disableSignUp, disableImplicitSignUp});
  }
  if (result.oauth) provider('oidc', result.oauth.providerId, result.oauth);
  if (result.social) provider('social', result.social.id, result.social.options);
  for (const extension of result.plugins ?? []) {
    if (extension.id === 'generic-oauth') {
      for (const options of extension.options.config) provider('oidc', options.providerId, options);
      continue;
    }
    if (!extension.id || ids.has(extension.id) || extension.middlewares || extension.init || extension.hooks || extension.schema || extension.onRequest || extension.onResponse)
      throw Error('Unsupported authenticator plugin');
    ids.add(extension.id);
    for (const endpoint of Object.values(extension.endpoints ?? {})) {
      if (!endpoint.path || endpoint.options.metadata?.SERVER_ONLY || endpoint.options.metadata?.scope === 'server') continue;
      if (endpoint.options.method !== 'GET' || endpoints.has(endpoint.path)) throw Error('Unsupported authenticator endpoint');
      endpoints.set(endpoint.path, endpoint);
    }
  }
  if (action === 'endpoint') {
    const run = endpoints.get(input.path);
    if (!run) throw Error('Missing authenticator endpoint');
    return { body: await run({ method: 'GET', path: input.path, context: {} }) };
  }
  let publicSignIn;
  if (result.publicSignIn) {
    const { provider, mode = 'button', label, countsAsFallbackSignIn, inApp } = result.publicSignIn;
    publicSignIn = { provider, mode, label: text(label ?? definition.label), countsAsFallbackSignIn, inApp };
  }
  return { ids: [...ids], endpoints: [...endpoints.keys()], providerId: definition.providerId?.(entry, name), providers, publicSignIn };
}

installAuthenticatorTypes({ token: authenticatorTypesToken, registry, invoke });
