package tsroutes

import (
	"errors"
	"path/filepath"
	"strings"
)

const AuthenticationPlugin = "@nocobase/app-plugin-authentication"

func authenticationSource(directory, path, text string) (string, error) {
	rel, err := filepath.Rel(directory, path)
	if err != nil {
		return "", err
	}
	name := strings.TrimSuffix(filepath.ToSlash(rel), filepath.Ext(rel))
	part := func(from, to string) string {
		_, tail, ok := strings.Cut(text, from)
		section, _, end := strings.Cut(tail, to)
		if !ok || !end {
			err = errors.New("missing authentication module section: " + from)
		}
		return from + section
	}
	rest := func(from string) string {
		_, tail, ok := strings.Cut(text, from)
		if !ok {
			err = errors.New("missing authentication module tail: " + from)
		}
		return from + tail
	}
	switch name {
	case "index":
		return part("export { default }", "export * from"), err
	case "plugin", "audit", "routes/index":
		return text, nil
	case "route-kit":
		return `import { actionGuard } from 'nocobase-tsroutes:bridge';
` + part("import { actionAccess }", "import type { MiddlewareHandler") + part("import {\n  AUTHENTICATION_SETTINGS_ID", "export { AUTHENTICATION_SETTINGS_ID") + part("export { AUTHENTICATION_SETTINGS_ID", "const denyAll =") + part("const denyAll =", "/**\n * Refuses a session") + part("export function requireBrowserSession(", "    const current = context.get('auth')") + "    if (!context.get('browserSession'))\n" + part("      throw new ApiError({\n        status: 'PERMISSION_DENIED',\n        reason: 'AUTHENTICATION_BROWSER_SESSION_REQUIRED'", "/** Resolves the settings grant") + strings.Replace(rest("export function requireAuthenticationSettings("), "export function requireAuthenticationSettings(", "export function requireAuthenticationSettings(container) { return actionGuard(settingsGuard(container)); }\nfunction settingsGuard(", 1), err
	case "auth":
		return part("export const credentialRouteSecurity", "];") + "];", err
	case "route-support/authenticator-schemas":
		return text, nil
	case "authenticators/two-factor":
		return part("export const DEFAULT_TWO_FACTOR_ISSUER", "/**\n * Asks for the code"), err
	case "authenticators/builtin":
		return `import { DEFAULT_TWO_FACTOR_ISSUER, TRUST_DEVICE_DAYS, isTrustDeviceDays } from './two-factor.js';
import { defineAuthenticatorVariant } from './conflicts.js';
` + part("const SOCIAL_PROVIDERS", "/** The names") + part("const TRUST_DEVICE_DAYS_MESSAGE", "const CREDENTIAL_FIELDS") + part("const SIGN_UP_FIELD", "/** Registers "), err
	case "authenticators/compile":
		return "import { isSecretPath } from '@nocobase/config/providers/env';\n" + part("export const AUTHENTICATOR_NAME_PATTERN", "['credential'];") + "['credential'];\n" + rest("export function describeFailure("), err
	case "authenticators/administration":
		return `import { Config } from '@nocobase/config';
import { namedEntryConfig, previewNamedEntries } from '@nocobase/app-server/config';
import { isDeepStrictEqual } from 'node:util';
import { authenticatorError, lastSignInMethodError, serverText } from '../request-text.js';
import { secretsToEnterAgain, valueAt } from './kept-secrets.js';
import { AUTHENTICATOR_NAME_PATTERN, RESERVED_AUTHENTICATOR_NAMES } from './compile.js';
import { describeFailure } from './compile.js';
import { countProbe, runProbe } from 'nocobase-tsroutes:bridge';
` + part("const TESTS_PER_MINUTE =", "/** The longest") + `
const GROUP = 'auth.authenticators';
function mutationMethods(data) {
  const { name, type, fields, layers } = data;
  const key = GROUP + '.' + name;
  const defaults = new Config(), store = new Config(), env = new Config();
  const items = [];
  for (const [field, layer] of Object.entries(layers)) {
    const path = key + '.' + field;
    if (Object.hasOwn(layer, 'base')) defaults.set(path, layer.base);
    if (Object.hasOwn(layer, 'stored')) store.set(path, layer.stored);
    if (Object.hasOwn(layer, 'override')) env.set(path, layer.override);
    items.push({ path, source: Object.hasOwn(layer, 'override') ? 'env' : Object.hasOwn(layer, 'stored') ? 'store' : 'deployment',
      value: layer.override ?? layer.stored ?? layer.base, baseValue: layer.base, stored: Object.hasOwn(layer, 'stored') });
  }
  const types = new Map(data.unavailable ? [] : [[type, data.probe ? { ...data, test: runProbe } : data]]);
  const group = () => ({ path: GROUP, writable: true, discriminator: 'type', variants: { [type]: data },
    keyPattern: AUTHENTICATOR_NAME_PATTERN, reserved: RESERVED_AUTHENTICATOR_NAMES, protected: [] });
  const before = new Map(data.before.map(entry => [entry.name, entry]));
  const after = new Map(data.after.map(entry => [entry.name, entry]));
  const options = { running: () => ({ snapshot: { entries: data.plan ? after : before } }),
    linkedAccounts: () => new Map(Object.entries(data.counts)) };
  const referencesTo = () => data.references;
  const providerIdOf = () => data.providerId;
  const keepSignInPossible = text => {
    if (data.hadSignIn && !data.hasSignIn) throw lastSignInMethodError(text);
  };
  let prepared;
  const config = {
    status: () => ({ store: { name: 'database' } }),
    namedEntries: () => [group()], items: () => items,
    layers: () => ({ defaults: defaults.raw(), store: store.raw(), env: env.raw() }),
    isStored: path => Object.hasOwn(layers[path.slice(key.length + 1)] ?? {}, 'stored'),
    isSensitive: path => fields.some(field => field.secret && path === key + '.' + field.path),
    provenance(path) {
      const variable = layers[path.slice(key.length + 1)]?.variable;
      if (variable) return { source: 'env', variable };
    },
    get(path) {
      if (path === GROUP) return current;
      return valueAt(current, path.slice(GROUP.length + 1));
    },
    update(changes, { actor, expectedRevision, dryRun }) {
      if (data.plan) throw new Error('Repeated authenticator update');
      if (dryRun) prepared = { actor, expectedRevision, changes };
      else {
        if (!prepared || prepared.changes !== changes || prepared.actor !== actor || prepared.expectedRevision !== expectedRevision)
          throw new Error('Unverified authenticator plan');
        data.plan = prepared;
      }
      return { shadowed: data.shadowed };
    },
  };
  const current = previewNamedEntries(config, GROUP, { changes: [] });
  for (const entry of before.values()) if (entry.name !== name) current[entry.name] = { type: entry.type };
  const entriesOf = namedEntryConfig(config, GROUP);
` + part("  const declaredFields =", "  /** An entry's name on") + part("  const entryOf =", "  const providerIdOf =") + part("  const requireWritable =", "      let checked: AuthenticatorCompileSnapshot;") + `      const checked = { entries: after };
` + part("      const running = options.running().snapshot.entries;", "  const describeEntry =") + `  return {
` + part("    async create(text,", "    async admitTest(") + part("    async test(text,", "      const context = options.context(name);") + `      try {
        const { ok, code, message } = await definition.test();
` + part("        const shown = message", "      } finally {\n        clearTimeout(timer);") + `      }
    },
  };
}
` + part("function hasValue(", "function setAt(") + rest("function removeAt(") + `import { createServiceToken } from '@nocobase/service-provider';
import { discovery } from 'nocobase-tsroutes:bridge';
function catalogMethods(data) {
  const catalog = new Map(data.catalog.map(entry => [entry.name, entry]));
  const types = new Map(data.types.map(def => [def.type, def]));
  const variants = Object.fromEntries(data.types.filter(def => def.declared).map(def => [def.type, def]));
  const declaredFields = type => types.get(type).fields;
  const options = { running: () => ({ snapshot: { entries: catalog } }) };
  const providerIdOf = (name, entry) => entry.providerId;
  const referencesTo = (text, name) => catalog.get(name).references;
` + part("  const stateOf =", "    const path = \x60") + `    const { values, secrets, hints: callbackHints } = inspection;
` + strings.NewReplacer("sourceOf(items.get(`${path}.type`))", "inspection.source", "!!definition?.test", "definition?.testable ?? false", "declared.get(path)?.writable", "declared.has(path)").Replace(part("    return {\n      name,\n      type: entry.type,\n      typeLabel:", "  /** The authenticators people sign in with")) + `  return {
    async list(text, { canConfigure }) {
      const counts = new Map(Object.entries(data.counts));
      const entries = data.catalog.map(entry => ({ name: entry.name, entry, inspection: entry }));
      const storeEnabled = data.storeEnabled;
      const writable = storeEnabled;
` + strings.NewReplacer("            items,", "            catalog,", "types.list()", "data.types", "!!definition.test", "definition.testable", "config.revisions?.().store ?? ''", "data.revision").Replace(part("      return {\n        data: entries.map(", "    async create(text,")) + `  };
}
` + part("function describeField(", "/** Where an entry is defined") + part("export const authenticatorAdministrationToken", "  const entriesOf") + part("  const signInLabel", "  const entryOf") + `  return {
` + strings.Replace(part("    async admitTest(", "    async test(text,"), "options.countTest(userId)", "countProbe(userId)", 1) + `    test: (...args) => mutationMethods({ ...discovery().mutation, probe: true }).test(...args),
    create: (...args) => mutationMethods(discovery().mutation).create(...args),
    update: (...args) => mutationMethods(discovery().mutation).update(...args),
    remove: (...args) => mutationMethods(discovery().mutation).remove(...args),
    list: (...args) => catalogMethods(discovery()).list(...args),
    hasOtherSignInMethod: () => discovery().patch.otherSignIn,
` + part("    active(text) {", "function describeField"), err

	case "settings-configuration":
		return `import { discovery } from 'nocobase-tsroutes:bridge';
import { Config } from '@nocobase/config';

function settingsAccessor() {
  const patch = discovery().patch;
  const defaults = new Config(), store = new Config();
  for (const [path, layer] of Object.entries(patch.layers)) {
    if (Object.hasOwn(layer, 'base')) defaults.set(path, layer.base);
    if (Object.hasOwn(layer, 'stored')) store.set(path, layer.stored);
  }
  return {
    layers: () => ({ defaults: defaults.raw(), store: store.raw() }),
    get(path) {
      if (path === 'auth') return { emailAndPassword: { enabled: patch.passwordSignIn }, passwordReset: { mailer: patch.mailer } };
      return patch.layers[path]?.current;
    },
    isStored: path => Object.hasOwn(patch.layers[path], 'stored'),
    provenance(path) {
      const variable = patch.layers[path].variable;
      if (variable) return { source: 'env', variable };
    },
    update(changes, { actor, expectedRevision }) {
      if (patch.plan) throw new Error('Repeated authentication settings update');
      patch.plan = { actor, expectedRevision, changes };
      return patch.change;
    },
  };
}
` + strings.Replace(strings.Replace(text, "import { hasMailSender, type AuthConfig } from './config.js';", "const hasMailSender = () => discovery().diagnosis.sender;", 1), "  if (!config.update", "  config = settingsAccessor();\n  if (!config.update", 1), err
	case "config":
		return part("export const AUTH_NUMBER_LIMITS", "/** Better Auth's own password lengths") + part("export function hasVerificationEmailSender(", "/**\n * Whether this plugin can") + part("export function registrationFeedbackWarning(", "/**\n * Declares the"), err
	case "settings":
		return `import { registrationFeedbackWarning, hasVerificationEmailSender } from './config.js';
import { discovery } from 'nocobase-tsroutes:bridge';
export function configuredProviders(auth, hidden) {
  return (discovery().providers ?? []).filter(p => !hidden.has(p.id)).map(p => ({ ...p, missing: p.missing ?? [] }));
}
` + part("const NAMESPACE =", "/** Tells where") + part("function pluginOptions(", "/** A configured single") + part("export function providersStatus(", "  const originOf = createOriginResolver") + `  const originOf = path => input.origins[path];
` + part("  const items = new Map(input.items", "  const secretConfig = context.secretConfig") + part("  return {\n    issues,", "      signingKeys: {") + `      signingKeys: input.signingKeys,
` + rest("      encryptOAuthTokens: value("), err
	case "settings-service":
		return `import { createServiceToken } from '@nocobase/service-provider';
import { discovery } from 'nocobase-tsroutes:bridge';
import { configuredProviders, collectAuthenticationSettings } from './settings.js';
function settingsInput(data, methods) {
  const { values, entries, origins, diagnosis } = data;
  const items = [];
  for (const [path, setting] of Object.entries(values)) {
    origins[path] = setting.origin;
    if (Object.hasOwn(setting, 'editable')) items.push({ path, storeWritable: true, editable: setting.editable });
  }
  const field = path => values['auth.' + path].value;
  const password = key => field('emailAndPassword.' + key);
  const enabled = field('passwordReset.enabled');
  const emailAndPassword = {
    enabled: password('enabled'), disableSignUp: !password('disableSignUp'),
    autoSignIn: password('autoSignIn'), requireEmailVerification: password('requireEmailVerification'),
    minPasswordLength: password('minPasswordLength'), maxPasswordLength: password('maxPasswordLength'),
  };
  const auth = { emailAndPassword, passwordReset: { mailer: field('passwordReset.mailer') ?? undefined } };
  const session = { expiresIn: field('session.expiresIn'), updateAge: field('session.updateAge'),
    storeSessionInDatabase: field('session.storeSessionInDatabase'), cookieCache: { enabled: field('session.cookieCache.enabled') } };
  const plugins = entries.flatMap(entry => entry.pluginIds.map(id => ({ id })));
  const options = { emailAndPassword, session, plugins, account: { encryptOAuthTokens: data.encryptOAuthTokens } };

  const context = { options, sessionConfig: session, password: { config: emailAndPassword },
    secondaryStorage: data.secondaryStorage, authCookies: { sessionToken: { attributes: data.cookie } },
    rateLimit: { enabled: field('rateLimit.enabled'), window: field('rateLimit.window'), max: field('rateLimit.max') } };
  return { ...data, auth, items, publicOrigin: data.publicOrigin || undefined,
    authentication: { administrationContext: () => context,
      passwordResetDiagnosis: () => ({ ...diagnosis, enabled: enabled === true, disabled: enabled === false }) },
    methods: { hiddenProviders: methods.hiddenProviders,
      list: () => data.methods.map(method => ({ ...method, describe: () => method })) },
    authenticators: { entries: new Map(entries.map(entry => [entry.name, entry])),
      managedProviderIds: new Set(entries.flatMap(entry => entry.providerIds)) },
  };
}
` + part("export const authenticationSettingsServiceToken", "export interface AuthenticationSettingsServiceOptions") + part("export function createAuthenticationSettingsService", "      const { config } = options;") + `      const data = discovery();
      const settings = await collectAuthenticationSettings(settingsInput(data, options.methods));
      return { configuration: { ...data.configuration, canConfigure }, ...settings };
    },
` + part("    async providers()", "/**\n * The declared section"), err
	case "providers/authentication":
		return `import { ServiceProvider } from '@nocobase/service-provider';
import { discovery, discoveryAuth, authenticationProblems } from 'nocobase-tsroutes:bridge';
import { loggingToken } from '@nocobase/app-server/logging';
import { registrationFeedbackWarning } from '../config.js';
import { settleShutdown } from '../shutdown.js';
import { authorizationToken } from '@nocobase/app-plugin-authorization';
import { actionAccess } from '@nocobase/authorization/core/access';
import { authenticationToken, signInMethodsToken, AUTHENTICATION_SETTINGS_ID, authenticationAuthorizationToken, authenticationSettingsAccessToken, authenticationSettingsConfigureAccessToken } from '../tokens.js';
import { authenticationSettingsServiceToken, createAuthenticationSettingsService } from '../settings-service.js';
import { authenticatorAdministrationToken, createAuthenticatorAdministration } from '../authenticators/administration.js';
` + part("export class AuthenticationProvider", "  /** The built-in sender") + part("  private shutdownPromise?", "  /** The authenticator types") + part("  private booted =", "  /** Every change") + part("  public override register()", "    registerBuiltinAuthenticators") + `    this.app.container.instance(loggingToken, { getLogger: () => ({
      warn: ({ configKey, diagnostic, fix }, message) => globalThis.console.warn(configKey, message, diagnostic ?? fix),
    }) });
    this.app.container.singleton(signInMethodsToken, () => ({ hiddenProviders: () => new Set(discovery().hidden) }));
` + part("    this.app.container.singleton(\n      authenticationSettingsServiceToken,", "          authenticators: () =>") + `        }),
    );
` + part("    this.app.container.singleton(\n      authenticatorAdministrationToken,", "          types: this.authenticatorTypes,") + `          types: { get: type => discovery().entries?.find(item => item.type === type) },
          running: () => ({ snapshot: { publicSignIn: discovery().publicSignIn, entries: discovery().entries ?? [] } }),
` + part("          hiddenProviders: () =>", "          passwordSignIn: () =>") + `        }),
    );
  }
` + part("  public override async boot()", "    if (container.has(authenticationAuthorizationToken))") + `    container.instance(authenticationAuthorizationToken, container.resolve(authorizationToken));
` + part("    if (container.has(authenticationAuthorizationToken))", "    // Select now, with stored settings") + part("    const warning = registrationFeedbackWarning(", "    // Better Auth's endpoints are the browser") + `  }
` + part("  public override ready()", "  private createAuthentication(") + `  private createAuthentication() { return discoveryAuth; }
  private compileAuthenticators() { return { entries: authenticationProblems() }; }
` + part("  private logger()", "  private buildContext(") + part("  private reportAuthenticatorProblems(", "  /** Better Auth's options from the configuration") + `}`, err
	}
	return text, nil
}
