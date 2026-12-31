import { createServiceToken } from '@nocobase/service-provider';
import { apiErrorHandler, authenticationToken, installLDAP } from 'nocobase-tsroutes:bridge';
import { authLdapServiceToken, ldapDirectoryFactoryToken } from './tokens.js';
import { ldap } from './better-auth.js';

export { authenticationToken };
export const cachingToken = createServiceToken('caching');
export const loggingToken = createServiceToken('logging');
export const AUTHENTICATION_SETTINGS_ID = 'authentication.settings';
const directory = 'authLdap.directory';
function denied() { throw new Error('LDAP credentials and transport are restricted to the host'); }
export { denied as readFileSync, denied as statSync, denied as createSecureContext, denied as createPrivateKey,
  denied as X509Certificate, denied as lookup, denied as Client, denied as createHash, denied as setSessionCookie };
export class NoSuchObjectError extends Error {}
export class ResultCodeError extends Error {}
export class SizeLimitExceededError extends ResultCodeError {}
export class APIError extends Error { static from() { return denied(); } }
export function createAuthEndpoint(path, options, handler) {
  if (path !== '/sign-in/ldap' || options.method !== 'POST' || !options.metadata.noStore) denied();
  return Object.assign(handler, { path, options });
}
export function isIP(host) {
  if (host.includes(':')) {
    try { return new URL('http://[' + host + ']/').hostname ? 6 : 0; } catch { return 0; }
  }
  const parts = host.split('.');
  return parts.length === 4 && parts.every(x => /^(0|[1-9]\d{0,2})$/.test(x) && +x <= 255) ? 4 : 0;
}
function call(method, args = {}) {
  const result = __nocobaseHost('ldap.' + method, args);
  if (Object.hasOwn(result, 'error')) denied();
  return result.value;
}
export const settingsRouteError = () => apiErrorHandler;
function guard(id, action) {
  return async (ctx, next) => {
    if (call('access', {id, action}) !== true) denied();
    await next();
  };
}
export const requireAuthenticationSettings = () => guard(AUTHENTICATION_SETTINGS_ID, 'read');
export const settingsGuard = guard;
export function describeAudit(options) {
  if (options.action !== 'authLdap:testConnection' || options.captureBody !== false || options.resource !== 'authLdap') denied();
  return async (ctx, next) => {
    if (ctx.req.method !== 'POST' || !ctx.req.path.endsWith('/authLdap/connection/test')) denied();
    await next();
  };
}

installLDAP((container, settings, required) => {
  const plugin = settings.endpointInstalled ? ldap({ app: { container } }) : undefined;
  const initializers = new Set();
  const config = { ...settings.ldap };
  if (settings.bindConfigured) config.bindPassword = 'host:configured';
  let registered = false, placed = false;
  container.instance(ldapDirectoryFactoryToken, () => ({
    probe: username => call('probe', { username }), authenticate: denied,
  }));
  container.instance(cachingToken, { getCounter({ namespace }) {
    if (namespace !== 'auth-ldap-connection-tests') denied();
    return { increment(actor, amount, window) {
      if (amount !== 1) denied();
      return call('count', {actor, window});
    } };
  } });
  return {
    authentication: {
      required(options) {
        if (!options?.scopedKeys || Object.keys(options).length !== 1) denied();
        return required;
      },
      plugin: id => id === 'ldap' ? plugin : undefined,
      pluginApi: id => id === 'ldap' ? plugin?.endpoints : undefined,
      addUserInitializer(fn) {
        initializers.add(fn);
        return () => initializers.delete(fn);
      },
    },
    authorization: {
      middleware: () => async (ctx, next) => {
        if (!ctx.get('auth')?.user?.id) denied();
        await next();
      },
      settings: { add(resource) {
        if (registered || resource.id !== directory || resource.actions.length !== 1 || resource.actions[0].name !== 'testConnection' || resource.actions[0].risk !== 'sensitive') denied();
        registered = true;
      } },
      ui: { place(subject, placement) {
        if (!registered || subject.type !== 'settings' || subject.id !== directory || placement.section !== 'authorization') denied();
        placed = true;
      } },
      permissionSets: { get(key) { return call('permissionSets').find(set => set.key === key && set.exists); } },
    },
    get(key) {
      if (key === 'ldap') return config;
      if (key === 'auth') return {plugins: plugin ? [plugin] : []};
    },
    boot() {
      const service = container.resolve(authLdapServiceToken);
      if (!registered || !placed || initializers.size !== 1 || service.endpointInstalled() !== Boolean(plugin)) denied();
      const view = service.view.bind(service);
      service.view = async () => {
        const result = await view();
        result.tls.caConfigured = Boolean(settings.caConfigured);
        result.tls.clientCertificateConfigured = Boolean(settings.clientConfigured);
        return result;
      };
    },
  };
});
