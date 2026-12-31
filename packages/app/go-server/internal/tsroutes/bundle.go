package tsroutes

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/evanw/esbuild/pkg/api"
	"nocobase.local/server/internal/tsjobs"
	"nocobase.local/server/internal/tsquery"
	"nocobase.local/server/internal/tsvariants"
)

const bundleHeader = "// nocobase-tsroutes-bundle v1\n"

//go:embed bridge.js
var bridge string

//go:embed authorization_start.js
var authorizationStart string

//go:embed concurrency.js
var concurrencyModule string

//go:embed agent_subjects.js
var agentSubjectModule string

//go:embed schema.js
var schemaModule string

//go:embed schema-hash.js
var schemaHashModule string

//go:embed demo_dataset.js
var demoDatasetModule string

//go:embed workflow.js
var workflowModule string

//go:embed broker.js
var brokerModule string

//go:embed queue.js
var queueModule string

//go:embed realtime.js
var realtimeModule string

//go:embed mail.js
var mailModule string

//go:embed binary.js
var binaryModule string

//go:embed rules.js
var ruleModule string

//go:embed verification.js
var verificationModule string

//go:embed web_push.js
var webPushModule string

//go:embed ldap.js
var ldapModule string

//go:embed foundation.js
var foundationModule string

//go:embed files.js
var filesModule string

//go:embed file_repository.js
var fileRepositoryModule string

//go:embed scheduler.js
var schedulerModule string

//go:embed scheduler_settings.js
var schedulerSettingsModule string

//go:embed api_keys.js
var apiKeysModule string

//go:embed key_idle.js
var keyIdleModule string

//go:embed key_settings.js
var keySettingsModule string

//go:embed config_store.js
var configStoreModule string

//go:embed explorer.js
var explorerModule string

//go:embed table_settings.js
var tableSettingsModule string

//go:embed print.js
var printModule string

//go:embed notifications.js
var notificationModule string

//go:embed authenticators.js
var authenticatorModule string

//go:embed path.js
var pathModule string

// Package bundles a plugin and its JavaScript dependencies for a deployment
// that has no source checkout or node_modules. The output is a .js entry for Prepare.
func Package(entry, output string) error {
	return packageRoutes(entry, output, "")
}

func PackageUsersWithDepartments(entry, output, department string) error {
	if !pluginServer(filepath.Dir(entry), "app-plugin-users") || !pluginServer(filepath.Dir(department), "app-plugin-department") {
		return errors.New("invalid Users and Department package entries")
	}
	return packageRoutes(entry, output, department)
}

func PackageAuthentication(entry, output, authorization string) error {
	if !pluginServer(filepath.Dir(entry), "app-plugin-authentication") || !pluginServer(filepath.Dir(authorization), "app-plugin-authorization") {
		return errors.New("invalid Authentication and Authorization package entries")
	}
	return packageRoutes(entry, output, authorization)
}

func packageRoutes(entry, output, companion string) error {
	if filepath.Ext(output) != ".js" {
		return errors.New("TS route bundle output must have a .js extension")
	}
	source, err := bundle(entry, companion)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(output), ".tsroutes-*.js")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.WriteString(source)
	if err := errors.Join(writeErr, file.Chmod(0644), file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), output)
}

func bundle(entry, companion string) (string, error) {
	entry, err := filepath.Abs(entry)
	if err != nil {
		return "", err
	}
	if companion != "" {
		companion, err = filepath.Abs(companion)
		if err != nil {
			return "", err
		}
	}
	directory := filepath.Dir(entry)
	result := api.Build(api.BuildOptions{
		AbsWorkingDir: directory,
		Stdin: &api.StdinOptions{
			Contents: `import * as entry from ` + jsString(entry) + `;
import { invoke } from 'nocobase-tsroutes:bridge';
export const run = (input) => invoke(entry.default, input, entry);
export const validate = input => validateVariant(entry.default, input);
` + tsvariants.Adapter,
			ResolveDir: directory,
			Sourcefile: "tsroutes-entry.js",
		},
		Bundle: true, Platform: api.PlatformBrowser, Format: api.FormatIIFE,
		GlobalName: "__nocobaseTSRoutes", Target: api.ES2022,
		MinifySyntax: true, MinifyWhitespace: true, MinifyIdentifiers: true,
		Define: map[string]string{
			"import.meta.dirname":  "__nocobaseModuleDirname",
			"import.meta.filename": "__nocobaseModuleFilename",
			"import.meta.url":      "__nocobaseModuleURL",
		},
		Plugins: []api.Plugin{{Name: "tsroutes", Setup: setupBundle(directory, companion)}},
	})
	if len(result.Errors) > 0 {
		return "", fmt.Errorf("bundle TS routes: %s", strings.Join(api.FormatMessages(result.Errors, api.FormatMessagesOptions{Kind: api.ErrorMessage}), ""))
	}
	return bundleHeader + string(result.OutputFiles[0].Contents) + `
export function invoke(input) { return __nocobaseTSRoutes.run(input); }
export function validateConfig(input) { return __nocobaseTSRoutes.validate(input); }
`, nil
}

func pluginServer(dir, name string) bool {
	if filepath.Base(dir) != "server" {
		return false
	}
	pkg := filepath.Dir(dir)
	if filepath.Base(pkg) == "dist" {
		pkg = filepath.Dir(pkg)
	}
	return filepath.Base(pkg) == name
}

func setupBundle(directory, companion string) func(api.PluginBuild) {
	sources := map[string]string{
		"@nocobase/app-plugin-concurrency/server": concurrencyModule + `
export { NativeInstance as MutexConcurrencyInstance };
export * from './index.js';
export { default } from './index.js';
`,
		"@nocobase/app-plugin-agents/server/tokens": agentSubjectModule,
		"@nocobase/app-plugin-demo-mode/server/tokens": demoDatasetModule,
		"nocobase-tsroutes:bridge":                  bridge,
		"nocobase-tsroutes:schema":                  schemaModule,
		"nocobase-tsroutes:schema-hash":             schemaHashModule,
		"nocobase-tsroutes:binary":                  binaryModule,
		"nocobase-tsroutes:print":             printModule,
		"node:fs/promises":                    `export { readFile } from 'nocobase-tsroutes:print';`,
		"carbone":                             `export { converter as default } from 'nocobase-tsroutes:print';`,
		"nocobase-tsroutes:print-scope":       `export { FormatterScope as AsyncLocalStorage } from 'nocobase-tsroutes:print';`,
		"node:util/types":                     `export const isPromise = value => value instanceof Promise;`,
		"nocobase-tsroutes:broker":            brokerModule,
		"@nocobase/app-server/message-broker": `export { messageBrokerServiceToken } from 'nocobase-tsroutes:broker';`,
		"@nocobase/message-broker":            `export { ack, retry, reject } from 'nocobase-tsroutes:broker';`,
		"nocobase-tsroutes:realtime":          realtimeModule,
		"@nocobase/app-server/realtime":       `export { realtimeServiceToken } from 'nocobase-tsroutes:realtime';`,
		"node:crypto":                         `export { randomUUID } from 'nocobase-tsroutes:realtime';`,
		"nocobase-tsroutes:workflow":          workflowModule,
		"node:async_hooks":                    `export { AsyncLocalStorage } from 'nocobase-tsroutes:workflow';`,
		"node:timers/promises":                `export { delay as setTimeout } from 'nocobase-tsroutes:workflow';`,
		"node:util": `export function isDeepStrictEqual(a, b) {
  if (Object.is(a, b)) return true;
  if (!a || !b || typeof a !== 'object' || typeof b !== 'object' || Object.getPrototypeOf(a) !== Object.getPrototypeOf(b)) return false;
  if (a instanceof Date) return Object.is(a.getTime(), b.getTime());
  const keys = Object.keys(a);
  return keys.length === Object.keys(b).length && keys.every(key => Object.hasOwn(b, key) && isDeepStrictEqual(a[key], b[key]));
}`,
		"@nocobase/app-server/logging": `import { installWorkflow } from 'nocobase-tsroutes:workflow';
import { installWorkflowServices } from 'nocobase-tsroutes:bridge';
installWorkflowServices(installWorkflow);
export { loggingToken } from 'nocobase-tsroutes:workflow';`,
		"@nocobase/app-server/sample-data": `export { sampleDataToken, sampleDataRecordName } from 'nocobase-tsroutes:bridge';`,
		"@nocobase/app-plugin-notification": `import { createNotificationRegistry } from './registry.js';
import { notificationExtensionRegistryToken } from './tokens.js';
import { installNotificationChannels } from 'nocobase-tsroutes:bridge';
export { notificationPublicOrigin, resolveNotificationTargetUrl } from './target-url.js';
export { validateNotificationTarget } from '../shared/target.js';
export { createNotificationRegistry, notificationExtensionRegistryToken };
installNotificationChannels(notificationExtensionRegistryToken, createNotificationRegistry());`,
		"@nocobase/app-server/config": `export * from './config-variants.js';
export { resolveChannelType } from './channel-type.js';
export { defineAppConfig } from './define-app-config.js';
export { envString, envBoolean, envInteger } from '@nocobase/config/providers/env';`,
		"@nocobase/mailer": `export * from '@nocobase/mailer/config';
export function createMailTransport() { throw new Error('Mail delivery requires the host transport'); }`,
		"@nocobase/app-plugin-notification/server": notificationModule,
		"@nocobase/app-plugin-mail/server":         mailModule,
		"@nocobase/app-plugin-approvals/server": `export { approvalFunctionsToken } from '@nocobase/app-plugin-approvals/server/tokens';
export { defineApprovalFunction } from './code/functions.js';`,
		"@nocobase/app-plugin-approvals/server/tokens": `import { ApprovalFunctions } from './code/functions.js';
import { installApprovalFunctions } from 'nocobase-tsroutes:bridge';
installApprovalFunctions(ApprovalFunctions);
export { approvalFunctionsToken } from 'nocobase-tsroutes:bridge';`,
		"@nocobase/app-plugin-table-views/server": `export { tableViewSourcesToken, registerTableViewPermissions } from 'nocobase-tsroutes:bridge';
export { TableViewSourceRegistry, TableViewsService } from './providers/table-views.js';
export { TABLE_VIEWS_RESOURCE, TABLE_VIEWS_SECTION, operationTableViewAccess, tableViewOperations } from './access.js';
export { defineTableSource } from '../shared/table-views.js';
export { parseViewQuery, viewFilter, viewQueryError, viewSort } from './query.js';`,
		"@nocobase/app-plugin-table-views/server/tokens": `export { tableViewSourcesToken } from 'nocobase-tsroutes:bridge';`,
		"@nocobase/app-plugin-authorization/server":      `export { authorizationToken } from '@nocobase/app-plugin-authorization';`,
		"@nocobase/db": tsquery.Module,
		"nocobase-tsroutes:plugin-db": `import { requireServiceHost } from 'nocobase-tsroutes:bridge';
import { installRepositoryInput } from '@nocobase/db';
import { buildFilter, buildSelect, buildSort } from '@nocobase/repository-input';
installRepositoryInput({buildFilter, buildSelect, buildSort});
requireServiceHost();
export * from '@nocobase/db';`,
		"@nocobase/jobs":             tsjobs.Module,
		"@nocobase/app-server/jobs":  `export { jobExecutorServiceToken } from '@nocobase/jobs';`,
		"nocobase-tsroutes:queue":    queueModule,
		"@nocobase/app-server/queue": `export { queueServiceToken } from 'nocobase-tsroutes:queue';`,
		"@nocobase/queue":            `export { withChannel } from 'nocobase-tsroutes:queue';`,
		"node:path":                  pathModule,
		"path":                       pathModule,
		"@nocobase/app-server/i18n": `import { enableTranslations, i18nToken } from 'nocobase-tsroutes:bridge';
enableTranslations();
export { i18nToken };`,
		"nocobase-tsroutes:i18n-server": `import { enableTranslations } from 'nocobase-tsroutes:bridge';
enableTranslations();
export * from '@nocobase/i18n/server';`,
		"@nocobase/app-server/plugins": `export { defineServerPlugin } from 'nocobase-tsroutes:bridge';`,
		"@nocobase/app-server/router": `export { ApiError, defineApiRoutes, defineRepositoryApiRoutes, parseApiInput, defineRootRoutes, describeRoute, dataResponse, listResponse, emptyResponse, apiErrorHandler, apiErrorResponse, apiErrorResponses, apiValidator, resolver } from 'nocobase-tsroutes:bridge';
export function cliRoute(options) { return { 'x-cli': options }; }`,
		"hono/body-limit":                     `export { bodyLimit } from 'nocobase-tsroutes:bridge';`,
		"@nocobase/app-plugin-authentication": `export { authenticationToken } from 'nocobase-tsroutes:bridge';`,
		"@nocobase/app-plugin-authentication/server": `import { createSignInMethodRegistry } from './sign-in-methods.js';
import { installSignInMethods } from 'nocobase-tsroutes:bridge';
installSignInMethods(createSignInMethodRegistry());
export { authenticationToken, signInMethodsToken } from 'nocobase-tsroutes:bridge';
export { isPlaceholderEmail } from './placeholder-email.js';
export { userAdministrationServiceToken } from './tokens.js';
` + authenticatorModule,
		"@nocobase/app-plugin-authorization": `import { installAuthorization } from 'nocobase-tsroutes:bridge';
import { AuthorizationDeniedError, ResourceRegistry, ResourceTypeRegistry, SurfaceRegistry } from '@nocobase/authorization/core';
import { buildFilter, buildSelect, buildSort } from '@nocobase/repository-input';
import { uiPlugin } from './ui.js';
installAuthorization(AuthorizationDeniedError, {buildFilter, buildSelect, buildSort}, () => new ResourceRegistry(new ResourceTypeRegistry(), new SurfaceRegistry()), uiPlugin);
export { authorizationToken } from 'nocobase-tsroutes:bridge';`,
		"hono-openapi": `export { describeRoute, resolver } from 'nocobase-tsroutes:bridge';`,
		"hono":         `export { Hono } from 'nocobase-tsroutes:bridge';`,
	}
	broker := pluginServer(directory, "app-plugin-message-broker")
	if broker {
		sources["@nocobase/app-server/id-generator"] = `export { idGeneratorToken } from 'nocobase-tsroutes:broker';`
	}
	files := pluginServer(directory, "app-plugin-file")
	fileSDK := pluginServer(directory, "app-plugin-file-example")
	if fileSDK {
		sources["nocobase-tsroutes:file-repository"] = fileRepositoryModule
		sources["nocobase-tsroutes:plugin-db"] += `export { buildRepositoryPolicy } from 'nocobase-tsroutes:build-policy';
export { CollectionResolutionError } from 'nocobase-tsroutes:collection-errors';`
		sources["@nocobase/app-server/router"] += `export const appErrorDomain = 'app';`
	}
	if files {
		sources["nocobase-tsroutes:files"] = filesModule
	}
	approvals := pluginServer(directory, "app-plugin-approvals")
	if approvals {
		sources["@nocobase/app-server/router"] += "\nexport { apiBodyLimitMiddleware, declaredRouteActionsOf } from 'nocobase-tsroutes:bridge';"
		sources["@nocobase/app-plugin-authentication/server"] = `export { authenticationToken } from 'nocobase-tsroutes:bridge'; export const credentialRouteSecurity = [{cookieAuth:[]},{apiKeyAuth:[]},{runToken:[]}];`
	}
	discovery := pluginServer(directory, "app-plugin-authentication")
	roles := pluginServer(directory, "app-plugin-authorization")
	if roles {
		sources["nocobase-tsroutes:authorization-start"] = authorizationStart
		sources["@nocobase/app-plugin-authentication/server"] = `export { authenticationToken } from 'nocobase-tsroutes:bridge';
export { authenticationAuthorizationToken } from './tokens.js';
export { credentialRouteSecurity } from './auth.js';`
	}
	knowledge := pluginServer(directory, "app-plugin-knowledge")
	if knowledge {
		sources["nocobase-tsroutes:knowledge"] = knowledgeModule
		sources["@nocobase/app-plugin-agents/server/tokens"] = `export { agentsToken } from 'nocobase-tsroutes:bridge';`
		sources["@nocobase/app-plugin-authentication/server/route-kit"] = `export const credentialRouteSecurity = [{cookieAuth:[]},{apiKeyAuth:[]},{runToken:[]}];`
		sources["node:crypto"] += `export { createHash } from 'nocobase-tsroutes:workflow';`
	}
	if discovery {
		sources["@nocobase/app-server/router"] += "\nexport { getClientAddress, isApiExecutionResultObserved } from 'nocobase-tsroutes:bridge';"
		sources["@nocobase/app-server/config"] += `
export { planLeafPatch, commitNamedEntryChanges, namedEntryConfig, previewNamedEntries } from './named-entry-ops.js';
export { AppConfigInvalidError } from './validation.js';`
	}
	mailCore := pluginServer(directory, "app-plugin-mail")
	if mailCore {
		sources["nocobase-tsroutes:mail-core"] = mailCoreModule
		sources["@nocobase/app-server/config"] += `export { namedEntryConfig, planLeafPatch, commitNamedEntryChanges } from './named-entry-ops.js';`
		sources["nocobase-tsroutes:mail-metadata"] = mailMetadataModule
		sources["@nocobase/app-plugin-api-keys/server"] = `export { requireSignInSession } from './key-sessions.js';`
		sources["@nocobase/app-server/config"] += `export { envStrings } from '@nocobase/config/providers/env';`
		sources["node:crypto"] += `export { createHash } from 'nocobase-tsroutes:workflow'; export { randomBytes } from 'nocobase-tsroutes:mail-core';`
		sources["node:buffer"] = `export { utf8Buffer as Buffer } from 'nocobase-tsroutes:binary';`
	}
	notice := pluginServer(directory, "app-plugin-notification")
	if notice {
		sources["@nocobase/app-plugin-authentication"] += `import { createServiceToken } from '@nocobase/service-provider'; export const userAdministrationServiceToken = createServiceToken('notification.users');`
		sources["nocobase-tsroutes:notice"] = noticeModule
		sources["nocobase-tsroutes:notice_query"] = noticeQueryModule
		sources["nocobase-tsroutes:notice_kinds"] = noticeKindsModule
		sources["nocobase-tsroutes:notice_channels"] = noticeChannelsModule
		sources["nocobase-tsroutes:notice_settings"] = noticeSettingsModule
		sources["@nocobase/app-server/config"] += `
export { resolveConfigStoreType } from './store-config.js';
export { namedEntryConfig } from './named-entry-ops.js';
export { matchesConfigPath } from './config-rules.js';`
		sources["node:crypto"] += `export { createHash } from 'nocobase-tsroutes:workflow';`
		sources["node:timers/promises"] = `export { sleep as setTimeout } from 'nocobase-tsroutes:notice';`
	}
	users := pluginServer(directory, "app-plugin-users")
	if users {
		sources["nocobase-tsroutes:users"] = usersModule
		if companion != "" {
			sources["nocobase-tsroutes:users"] += `import { registerPeople } from 'nocobase-tsroutes:users_people';
registerDepartments = registerPeople;`
		}
		sources["nocobase-tsroutes:users_roles"] = usersRolesModule
		sources["nocobase-tsroutes:users_accounts"] = usersAccountsModule
		sources["nocobase-tsroutes:users_preferences"] = usersPreferencesModule
		sources["nocobase-tsroutes:users_invitations"] = usersInvitationsModule
		sources["@nocobase/app-plugin-users/server"] = `export { UserScopeError } from './user-scopes/service.js';`
		sources["@nocobase/app-plugin-authentication/server"] = `export { authenticationToken } from 'nocobase-tsroutes:bridge';
export { userAdministrationServiceToken, lockUserForAdministration } from 'nocobase-tsroutes:users';
export { UserAdministrationError } from './user-administration.js';
export { credentialHolds, credentialRouteSecurity } from './auth.js';`
		sources["@nocobase/app-plugin-api-keys/server"] = `export { isApiKeySession, requireSignInSession } from './key-sessions.js';
export { scopedApiKeysToken } from 'nocobase-tsroutes:users';`
		sources["@nocobase/app-server/router"] += `export { apiRateLimitMiddleware, executeIdempotentMutation, repositoryIdempotencyToken } from 'nocobase-tsroutes:users';`
		sources["@nocobase/app-server/config"] += `export { resolveConfigStoreType } from './store-config.js';`
		sources["@nocobase/app-server/logging"] = `export { loggingToken } from 'nocobase-tsroutes:users';`
		sources["@nocobase/app-plugin-notification/server"] = `export { notificationTemplateRegistryToken } from './templates.js';
export { notificationUserLocalesToken } from './tokens.js';`
	}
	departments := pluginServer(directory, "app-plugin-department")
	if departments {
		sources["nocobase-tsroutes:department"] = departmentModule
		sources["nocobase-tsroutes:department-query"] = departmentQueryModule
		sources["nocobase-tsroutes:department-directory"] = departmentDirectoryModule
		sources["@nocobase/app-plugin-authentication/server"] = `export { authenticationToken } from 'nocobase-tsroutes:bridge';
export { userAdministrationServiceToken, beforeUserRemovalToken } from 'nocobase-tsroutes:department';`
		sources["@nocobase/app-plugin-users/server"] = `export { setPrimaryDepartmentToken, userScopeServiceToken } from './tokens.js';
export { setPrimaryDepartment } from './record-access.js';
export { createUserScopeService, UserScopeError } from './user-scopes/service.js';
export { createUserRoleScopeRegistry } from './services/users.js';`
		sources["node:crypto"] += `export { createHash } from 'nocobase-tsroutes:workflow';`
	}
	organization := pluginServer(directory, "app-plugin-organization")
	if organization {
		sources["nocobase-tsroutes:organization"] = organizationModule
		sources["@nocobase/app-plugin-authentication/server"] = `export { authenticationToken } from 'nocobase-tsroutes:bridge';
export { userAdministrationServiceToken, beforeUserRemovalToken } from 'nocobase-tsroutes:organization';`
		sources["@nocobase/app-plugin-authorization/server"] += `export { anyScope, condition, idsScope } from './database/scope.js';`
	}
	demo := pluginServer(directory, "app-plugin-demo-mode")
	if demo {
		sources["nocobase-tsroutes:demo"] = demoModuleJS
		sources["nocobase-tsroutes:demo-accounts"] = demoAccountsJS
		sources["nocobase-tsroutes:demo-configuration"] = demoConfigurationJS
		sources["@nocobase/app-plugin-authentication/server"] = `export { authenticationToken } from 'nocobase-tsroutes:bridge'; export const credentialRouteSecurity = [{cookieAuth:[]},{apiKeyAuth:[]},{runToken:[]}];`
	}
	keys := pluginServer(directory, "app-plugin-api-keys")
	if keys {
		sources["nocobase-tsroutes:api-keys"] = apiKeysModule
		sources["nocobase-tsroutes:key-settings"] = keySettingsModule
		sources["nocobase-tsroutes:key-idle"] = keyIdleModule
		sources["@nocobase/app-plugin-authentication/server"] = `export { authenticationToken } from 'nocobase-tsroutes:bridge';
export { userAdministrationServiceToken } from './tokens.js';
export { defineAuthenticatorVariant } from './authenticators/conflicts.js';
export { isServiceAccount, credentialHolds, credentialRouteSecurity } from './auth.js';`
		sources["@nocobase/app-plugin-authorization"] += `
export { authorizationOptions } from 'nocobase-tsroutes:api-keys';
export { grantableAuthorizationOptions } from './options.js';
export { AuthorizationOptionsSchema } from './extension/schemas.js';`
	}
	scheduling := pluginServer(directory, "app-plugin-scheduler")
	if scheduling {
		sources["nocobase-tsroutes:scheduler"] = schedulerModule
		sources["nocobase-tsroutes:scheduler-settings"] = schedulerSettingsModule
		sources["@nocobase/app-server/jobs"] += `export { managedJobExecutorServiceToken } from 'nocobase-tsroutes:scheduler';`
		sources["node:crypto"] += `export { createHash } from 'nocobase-tsroutes:workflow';`
	}
	if notice || scheduling || keys {
		sources["@nocobase/app-server/config"] += `
export { planLeafPatch, commitNamedEntryChanges } from './named-entry-ops.js';
export { AppConfigRevisionConflictError } from './app-config.js';`
	}
	configuration := pluginServer(directory, "app-plugin-config")
	if configuration {
		sources["nocobase-tsroutes:config-store"] = configStoreModule
		sources["@nocobase/secrets"] = `export { isSecretsError } from './errors.js'; export { isSealedSecret } from './keyring.js';`
		sources["@nocobase/app-server/config"] += `
export { configStoreRegistryToken, configStoreToken, createConfigStoreRegistry } from './store-config.js';
export { configNotifierToken, createConfigNotifierRegistry, summarizeConfigNodes } from './sync.js';
export { matchesConfigPath } from './config-rules.js';
export { AppConfigInvalidError } from './validation.js';
export { configItemActions } from './app-config.js';`
		sources["@nocobase/app-server/secrets"] = `export { secretsServiceToken } from './token.js';
export { createSecretsTableStore } from './table-store.js';
export { isSecretsError } from '@nocobase/secrets';`
	}
	explorer := pluginServer(directory, "app-plugin-database-explorer")
	if explorer {
		sources["nocobase-tsroutes:explorer"] = explorerModule
		sources["nocobase-tsroutes:plugin-db"] += `
export { COLLECTION_ARTIFACT_FORMAT_VERSION } from 'nocobase-tsroutes:db-format';
export { BaseSchemaInspector } from 'nocobase-tsroutes:db-inspector';
export { numberValue, optionalString, rawRows } from 'nocobase-tsroutes:db-result';
export { numericCapabilities } from 'nocobase-tsroutes:db-column-capabilities';
export { normalizePhysicalDataType, normalizeReferentialAction, parseColumnDefault, temporalFractionalSecondsPrecision } from 'nocobase-tsroutes:db-type-normalization';
import 'nocobase-tsroutes:explorer';`
	}
	foundation := pluginServer(directory, "app-plugin-foundation")
	if foundation {
		sources["nocobase-tsroutes:foundation"] = foundationModule
		sources["node:fs"] = `export { existsSync } from 'nocobase-tsroutes:foundation';`
		sources["node:fs/promises"] = `export { readFile, access, sourceOnly as realpath, sourceOnly as stat } from 'nocobase-tsroutes:foundation';`
		sources["@babel/parser"] = `export { sourceOnly as parse } from 'nocobase-tsroutes:foundation';`
		sources["@nocobase/app-server/plugins"] += `
export { classifyPluginRegistration, deprecatedPluginEntries } from 'nocobase-tsroutes:registration-state';
export { resolvePluginSource, PLUGIN_SOURCES } from 'nocobase-tsroutes:plugin-source';
export { readCliPluginRegistrations } from 'nocobase-tsroutes:cli-registrations';
export { sourceOnly as findPluginSourceReferences } from 'nocobase-tsroutes:foundation';`
	}
	ldap := pluginServer(directory, "app-plugin-auth-ldap")
	if ldap {
		sources["nocobase-tsroutes:ldap"] = ldapModule
		sources["@nocobase/app-server/config"] += `export { envStrings } from '@nocobase/config/providers/env';`
		sources["@nocobase/app-plugin-authentication/server"] += `export const credentialRouteSecurity = [{cookieAuth:[]},{apiKeyAuth:[]},{runToken:[]}];`
	}
	push := pluginServer(directory, "app-plugin-notification-web-push")
	if push {
		sources["nocobase-tsroutes:web-push"] = webPushModule
		sources["node:crypto"] += "\nexport { createHash } from 'nocobase-tsroutes:web-push';"
		sources["@nocobase/app-plugin-notification/server"] = `export { notificationExtensionRegistryToken } from '@nocobase/app-plugin-notification';
export { notificationServiceToken } from 'nocobase-tsroutes:web-push';`
	}
	verify := pluginServer(directory, "app-plugin-verification")
	if verify {
		sources["nocobase-tsroutes:verification"] = verificationModule
		sources["@nocobase/app-server/router"] += "\nexport { getClientAddress } from 'nocobase-tsroutes:verification';"
		sources["@nocobase/app-plugin-authentication/server"] = "export { authenticationToken } from 'nocobase-tsroutes:bridge';export { isServiceAccount } from 'nocobase-tsroutes:verification';"
		sources["@nocobase/app-plugin-notification"] = "export { notificationServiceToken } from 'nocobase-tsroutes:verification';"
		sources["node:crypto"] += "\nexport { randomInt, randomBytes, createHash, createHmac, timingSafeEqual } from 'nocobase-tsroutes:verification';"
	}
	if notice || broker || verify || ldap {
		sources["nocobase-tsroutes:plugin-db"] += `
export { isUniqueConstraintViolation } from 'nocobase-tsroutes:unique-constraint';`
	}
	if roles || discovery || mailCore || notice || files || scheduling || configuration || explorer || broker || pluginServer(directory, "app-plugin-notification-in-app") {
		sources["@nocobase/app-server/logging"] = `import { createServiceToken } from '@nocobase/service-provider';
export const loggingToken = createServiceToken('logging');`
	}
	if pluginServer(directory, "app-plugin-notification-in-app") {

		sources["@nocobase/app-plugin-authentication/server"] = `import { userAdministrationServiceToken } from './tokens.js';
import { loggingToken } from '@nocobase/app-server/logging';
import { installInbox } from 'nocobase-tsroutes:bridge';
installInbox(userAdministrationServiceToken, loggingToken);
export { authenticationToken } from 'nocobase-tsroutes:bridge';
export { userAdministrationServiceToken };`
	}
	if pluginServer(directory, "app-plugin-table-views") {
		sources["@nocobase/app-server/router"] += `
export { apiBodyLimitMiddleware } from 'nocobase-tsroutes:bridge';
export { executeIdempotentMutation } from 'nocobase-tsroutes:table-settings';`
		sources["nocobase-tsroutes:table-settings"] = tableSettingsModule
	}
	rules := pluginServer(directory, "app-plugin-authz-default-access") || pluginServer(directory, "app-plugin-authz-sharing-rules") || pluginServer(directory, "app-plugin-authz-restriction-rules")
	if rules {
		sources["nocobase-tsroutes:rules"] = ruleModule
		sources["@nocobase/app-server/router"] += `
export { inspectApiRoutes } from 'nocobase-tsroutes:bridge';
export { addRepositoryRequestConstraint } from 'nocobase-tsroutes:repository-constraints';`
		sources["nocobase-tsroutes:plugin-db"] += `
export { normalizeRepositoryPolicy } from 'nocobase-tsroutes:normalize-policy';`
		sources["@nocobase/app-plugin-authorization/server"] += `export { AUTHORIZATION_SETTINGS_SECTION } from './ui.js';`
		sources["@nocobase/app-plugin-authentication/server"] = `export const credentialRouteSecurity = [{cookieAuth:[]},{apiKeyAuth:[]},{runToken:[]}];`
	}
	return func(build api.PluginBuild) {
		if approvals {
			build.OnResolve(api.OnResolveOptions{Filter: `^@nocobase/app-plugin-approvals/server/(route-kit|tokens)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				entry := build.Resolve("./"+filepath.Base(args.Path)+".js", api.ResolveOptions{ResolveDir: directory, Kind: args.Kind})
				return api.OnResolveResult{Path: entry.Path, Errors: entry.Errors}, nil
			})
		}
		if discovery && companion != "" {
			build.OnResolve(api.OnResolveOptions{Filter: `^@nocobase/app-plugin-authorization(/server)?$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				if args.PluginData == "dependency-owner" {
					return api.OnResolveResult{Path: companion}, nil
				}
				return api.OnResolveResult{Path: args.Path, Namespace: "tsroutes", PluginData: filepath.Dir(companion)}, nil
			})
		}
		if discovery {
			build.OnResolve(api.OnResolveOptions{Filter: `^@nocobase/app-plugin-authentication/server/route-kit$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				entry := build.Resolve("./route-kit.js", api.ResolveOptions{ResolveDir: directory, Kind: args.Kind})
				return api.OnResolveResult{Path: entry.Path, Errors: entry.Errors}, nil
			})
		}
		if roles || discovery {
			build.OnResolve(api.OnResolveOptions{Filter: `^@nocobase/audit$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				return api.OnResolveResult{Path: "nocobase-tsroutes:bridge", Namespace: "tsroutes"}, nil
			})
		}
		if roles {
			build.OnResolve(api.OnResolveOptions{Filter: `^nocobase-tsroutes:authorization-start$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				return api.OnResolveResult{Path: args.Path, Namespace: "tsroutes", PluginData: directory}, nil
			})
			build.OnResolve(api.OnResolveOptions{Filter: `^nocobase-tsroutes:writable-fields$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				owner := build.Resolve("@nocobase/db", api.ResolveOptions{ResolveDir: directory, Kind: args.Kind, PluginData: "dependency-owner"})
				if len(owner.Errors) != 0 {
					return api.OnResolveResult{Errors: owner.Errors}, nil
				}
				dep := build.Resolve("./repository/writable-fields.js", api.ResolveOptions{ResolveDir: filepath.Dir(owner.Path), Kind: args.Kind})
				return api.OnResolveResult{Path: dep.Path, Errors: dep.Errors}, nil
			})
			build.OnResolve(api.OnResolveOptions{Filter: `^@nocobase/app-plugin-authorization/server/route-kit$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				entry := build.Resolve("./route-kit.js", api.ResolveOptions{ResolveDir: directory, Kind: args.Kind})
				return api.OnResolveResult{Path: entry.Path, Errors: entry.Errors}, nil
			})
		}
		if knowledge {
			build.OnResolve(api.OnResolveOptions{Filter: `^(nocobase-tsroutes:knowledge|@nocobase/app-plugin-authentication/server/route-kit)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				return api.OnResolveResult{Path: args.Path, Namespace: "tsroutes", PluginData: directory}, nil
			})
		}
		if mailCore {
			build.OnResolve(api.OnResolveOptions{Filter: `^@nocobase/audit$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				return api.OnResolveResult{Path: "nocobase-tsroutes:mail-core", Namespace: "tsroutes", PluginData: directory}, nil
			})
			build.OnResolve(api.OnResolveOptions{Filter: `^(nocobase-tsroutes:mail-(core|metadata)|node:buffer)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				return api.OnResolveResult{Path: args.Path, Namespace: "tsroutes", PluginData: directory}, nil
			})
			build.OnResolve(api.OnResolveOptions{Filter: `^@nocobase/app-plugin-api-keys/server$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				if args.PluginData == "dependency-owner" { return api.OnResolveResult{}, nil }
				entry := build.Resolve(args.Path, api.ResolveOptions{ResolveDir: directory, Kind: args.Kind, PluginData: "dependency-owner"})
				return api.OnResolveResult{Path: args.Path, Namespace: "tsroutes", PluginData: filepath.Dir(entry.Path), Errors: entry.Errors}, nil
			})
		}
		if notice {
			build.OnResolve(api.OnResolveOptions{Filter: `^(nocobase-tsroutes:notice(_(query|settings|channels|kinds))?|@nocobase/audit)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				name := args.Path
				if name == "@nocobase/audit" {
					name = "nocobase-tsroutes:notice"
				}
				return api.OnResolveResult{Path: name, Namespace: "tsroutes", PluginData: directory}, nil
			})
		}
		if notice || mailCore {
			build.OnResolve(api.OnResolveOptions{Filter: `^@nocobase/app-server/support$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				owner := build.Resolve("@nocobase/app-server/router", api.ResolveOptions{ResolveDir: directory, Kind: args.Kind, PluginData: "dependency-owner"})
				if len(owner.Errors) != 0 {
					return api.OnResolveResult{Errors: owner.Errors}, nil
				}
				dep := build.Resolve("../support/paths.js", api.ResolveOptions{ResolveDir: filepath.Dir(owner.Path), Kind: args.Kind})
				return api.OnResolveResult{Path: dep.Path, Errors: dep.Errors}, nil
			})
		}
		if users {
			build.OnResolve(api.OnResolveOptions{Filter: `^(nocobase-tsroutes:users(_(roles|accounts|preferences|invitations|people))?|@nocobase/(app-plugin-users/server|audit)|hono/combine)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				name := args.Path
				if name == "nocobase-tsroutes:users_people" {
					return api.OnResolveResult{Path: filepath.Join(filepath.Dir(companion), "directory", "people"+filepath.Ext(companion))}, nil
				}
				if name == "@nocobase/audit" || name == "hono/combine" { name = "nocobase-tsroutes:users" }
				return api.OnResolveResult{Path: name, Namespace: "tsroutes", PluginData: directory}, nil
			})
			build.OnResolve(api.OnResolveOptions{Filter: `^@nocobase/app-plugin-(api-keys|notification)/server$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				if args.PluginData == "templates" { return api.OnResolveResult{}, nil }
				entry := build.Resolve(args.Path, api.ResolveOptions{ResolveDir: directory, Kind: args.Kind, PluginData: "templates"})
				return api.OnResolveResult{Path: args.Path, Namespace: "tsroutes", PluginData: filepath.Dir(entry.Path), Errors: entry.Errors}, nil
			})
		}
		if departments {
			build.OnResolve(api.OnResolveOptions{Filter: `^(@nocobase/(audit|app-plugin-concurrency/server)|nocobase-tsroutes:department(-directory|-query)?)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				name := args.Path
				if strings.HasPrefix(name, "@nocobase/") {
					name = "nocobase-tsroutes:department"
				}
				return api.OnResolveResult{Path: name, Namespace: "tsroutes"}, nil
			})
			build.OnResolve(api.OnResolveOptions{Filter: `^@nocobase/app-plugin-users/server(/tokens)?$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				if args.PluginData == "dependency-owner" {
					return api.OnResolveResult{}, nil
				}
				const users = "@nocobase/app-plugin-users/server"
				entry := build.Resolve(users, api.ResolveOptions{ResolveDir: directory, Kind: args.Kind, PluginData: "dependency-owner"})
				return api.OnResolveResult{Path: users, Namespace: "tsroutes", PluginData: filepath.Dir(entry.Path), Errors: entry.Errors}, nil
			})
		}
		if organization {
			build.OnResolve(api.OnResolveOptions{Filter: `^(nocobase-tsroutes:organization|@nocobase/app-plugin-users/server/tokens|hono/combine)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				return api.OnResolveResult{Path: "nocobase-tsroutes:organization", Namespace: "tsroutes"}, nil
			})
		}
		if demo {
			build.OnResolve(api.OnResolveOptions{Filter: `^nocobase-tsroutes:demo(-accounts|-configuration)?$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				return api.OnResolveResult{Path: args.Path, Namespace: "tsroutes", PluginData: directory}, nil
			})
		}
		if keys {
			build.OnResolve(api.OnResolveOptions{Filter: `^(nocobase-tsroutes:(api-keys|key-idle|key-settings)|@nocobase/(audit|app-plugin-notification/server))$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				module := args.Path
				if strings.HasPrefix(module, "@nocobase/") {
					module = "nocobase-tsroutes:api-keys"
				}
				return api.OnResolveResult{Path: module, Namespace: "tsroutes"}, nil
			})
		}
		if fileSDK {
			build.OnResolve(api.OnResolveOptions{Filter: `^(nocobase-tsroutes:file-repository|node:stream|@nocobase/(app-plugin-file/server|drive|app-server/drive))$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				if args.PluginData == "dependency-owner" { return api.OnResolveResult{}, nil }
				owner := build.Resolve("@nocobase/app-plugin-file/server", api.ResolveOptions{ResolveDir: directory, Kind: args.Kind, PluginData: "dependency-owner"})
				return api.OnResolveResult{Path: "nocobase-tsroutes:file-repository", Namespace: "tsroutes", PluginData: filepath.Dir(owner.Path), Errors: owner.Errors}, nil
			})
			build.OnResolve(api.OnResolveOptions{Filter: `^(nocobase-tsroutes:(build|normalize)-policy|nocobase-tsroutes:collection-errors|@nocobase/app-server/support)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				if args.PluginData == "dependency-owner" { return api.OnResolveResult{}, nil }
				pkg, file := "@nocobase/db", "./repository/policy/normalize.js"
				switch args.Path {
				case "nocobase-tsroutes:build-policy":
					file = "./repository/policy/build.js"
				case "nocobase-tsroutes:collection-errors":
					file = "./collection/resolver/errors.js"
				case "@nocobase/app-server/support":
					pkg, file = "@nocobase/app-server/router", "../support/index.js"
				}
				owner := build.Resolve(pkg, api.ResolveOptions{ResolveDir: directory, Kind: args.Kind, PluginData: "dependency-owner"})
				if len(owner.Errors) != 0 { return api.OnResolveResult{Errors: owner.Errors}, nil }
				dep := build.Resolve(file, api.ResolveOptions{ResolveDir: filepath.Dir(owner.Path), Kind: args.Kind})
				return api.OnResolveResult{Path: dep.Path, Errors: dep.Errors}, nil
			})
		}
		if files {
			build.OnResolve(api.OnResolveOptions{Filter: `^(nocobase-tsroutes:files|@nocobase/(audit|app-server/drive))$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				return api.OnResolveResult{Path: "nocobase-tsroutes:files", Namespace: "tsroutes"}, nil
			})
		}
		if scheduling {
			build.OnResolve(api.OnResolveOptions{Filter: `^(cron-parser|@nocobase/audit|nocobase-tsroutes:scheduler(-settings)?)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				module := "nocobase-tsroutes:scheduler"
				if args.Path == "nocobase-tsroutes:scheduler-settings" {
					module = args.Path
				}
				return api.OnResolveResult{Path: module, Namespace: "tsroutes"}, nil
			})
		}
		if configuration {
			build.OnResolve(api.OnResolveOptions{Filter: `^(nocobase-tsroutes:config-store|@nocobase/(audit|app-server/drive))$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				return api.OnResolveResult{Path: "nocobase-tsroutes:config-store", Namespace: "tsroutes"}, nil
			})
			build.OnResolve(api.OnResolveOptions{Filter: `^@nocobase/(app-server/)?secrets$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				if args.PluginData == "dependency-owner" {
					return api.OnResolveResult{}, nil
				}
				owner := build.Resolve(args.Path, api.ResolveOptions{ResolveDir: args.ResolveDir, Kind: args.Kind, PluginData: "dependency-owner"})
				return api.OnResolveResult{Path: args.Path, Namespace: "tsroutes", PluginData: filepath.Dir(owner.Path), Errors: owner.Errors}, nil
			})
		}
		if explorer {
			build.OnResolve(api.OnResolveOptions{Filter: `^nocobase-tsroutes:explorer$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				return api.OnResolveResult{Path: args.Path, Namespace: "tsroutes"}, nil
			})
			build.OnResolve(api.OnResolveOptions{Filter: `^nocobase-tsroutes:db-(registry|inspector|format|result|column-capabilities|type-normalization|postgres)$`, Namespace: "tsroutes"}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				module := strings.TrimPrefix(args.Path, "nocobase-tsroutes:db-")
				pkg, file := "@nocobase/db", "./schema/inspector/shared/"+module+".js"
				switch module {
				case "registry":
					file = "./collection/registry/registry.js"
				case "inspector":
					file = "./schema/inspector/base.js"
				case "format":
					file = "./collection/artifact/format.js"
				case "postgres":
					pkg, file = "@nocobase/db-postgres", "./inspectors/postgres.js"
				}
				owner := build.Resolve(pkg, api.ResolveOptions{ResolveDir: directory, Kind: args.Kind, PluginData: "dependency-owner"})
				if len(owner.Errors) != 0 {
					return api.OnResolveResult{Errors: owner.Errors}, nil
				}
				entry := build.Resolve(file, api.ResolveOptions{ResolveDir: filepath.Dir(owner.Path), Kind: args.Kind})
				return api.OnResolveResult{Path: entry.Path, Errors: entry.Errors}, nil
			})
		}
		if foundation {
			build.OnResolve(api.OnResolveOptions{Filter: `^(node:fs|@babel/parser|nocobase-tsroutes:foundation)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				return api.OnResolveResult{Path: args.Path, Namespace: "tsroutes"}, nil
			})
		}
		if rules {
			build.OnResolve(api.OnResolveOptions{Filter: `^nocobase-tsroutes:(repository-constraints|normalize-policy)$`, Namespace: "tsroutes"}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				pkg, file := "@nocobase/app-server/router", "./repository-constraints.js"
				if args.Path == "nocobase-tsroutes:normalize-policy" {
					pkg, file = "@nocobase/db", "./repository/policy/normalize.js"
				}
				owner := build.Resolve(pkg, api.ResolveOptions{ResolveDir: directory, Kind: args.Kind, PluginData: "dependency-owner"})
				if len(owner.Errors) != 0 {
					return api.OnResolveResult{Errors: owner.Errors}, nil
				}
				dep := build.Resolve(file, api.ResolveOptions{ResolveDir: filepath.Dir(owner.Path), Kind: args.Kind})
				return api.OnResolveResult{Path: dep.Path, Errors: dep.Errors}, nil
			})
			build.OnResolve(api.OnResolveOptions{Filter: `^@nocobase/(app-plugin-authorization/server/(extension|route-kit)|audit)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				owner := build.Resolve("@nocobase/app-plugin-authorization/server", api.ResolveOptions{ResolveDir: directory, Kind: args.Kind, PluginData: "dependency-owner"})
				return api.OnResolveResult{Path: "nocobase-tsroutes:rules", Namespace: "tsroutes", PluginData: filepath.Dir(owner.Path), Errors: owner.Errors}, nil
			})
		}
		if ldap {
			build.OnResolve(api.OnResolveOptions{Filter: `^(@nocobase/(app-plugin-(authentication|authorization)/server/route-kit|app-server/(caching|logging)|audit)|node:(fs|tls|net|dns/promises)|better-auth/(api|cookies)|ldapts)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				return api.OnResolveResult{Path: "nocobase-tsroutes:ldap", Namespace: "tsroutes", PluginData: directory}, nil
			})
			build.OnResolve(api.OnResolveOptions{Filter: `^node:crypto$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				if args.Namespace == "file" && pluginServer(args.ResolveDir, "app-plugin-auth-ldap") {
					return api.OnResolveResult{Path: "nocobase-tsroutes:ldap", Namespace: "tsroutes", PluginData: directory}, nil
				}
				return api.OnResolveResult{}, nil
			})
		}
		if push {
			build.OnResolve(api.OnResolveOptions{Filter: `^(nocobase-tsroutes:web-push|@nocobase/app-server/(caching|secrets|logging)|@nocobase/app-plugin-api-keys/server|\.\.?/(keys|transport)\.js)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				if strings.HasPrefix(args.Path, ".") && !pluginServer(filepath.Clean(filepath.Join(args.ResolveDir, filepath.Dir(args.Path))), "app-plugin-notification-web-push") {
					return api.OnResolveResult{}, nil
				}
				return api.OnResolveResult{Path: "nocobase-tsroutes:web-push", Namespace: "tsroutes", PluginData: directory}, nil
			})
		}
		if verify {
			build.OnResolve(api.OnResolveOptions{Filter: `^(nocobase-tsroutes:verification|@nocobase/app-server/(caching|secrets|logging)|@nocobase/app-plugin-api-keys/server)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				return api.OnResolveResult{Path: "nocobase-tsroutes:verification", Namespace: "tsroutes"}, nil
			})
		}
		if notice || broker || verify || ldap {
			build.OnResolve(api.OnResolveOptions{Filter: `^nocobase-tsroutes:unique-constraint$`, Namespace: "tsroutes"}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				owner := build.Resolve("@nocobase/db", api.ResolveOptions{ResolveDir: directory, Kind: args.Kind, PluginData: "dependency-owner"})
				if len(owner.Errors) != 0 {
					return api.OnResolveResult{Errors: owner.Errors}, nil
				}
				dep := build.Resolve("./database/unique-constraint.js", api.ResolveOptions{ResolveDir: filepath.Dir(owner.Path), Kind: args.Kind})
				return api.OnResolveResult{Path: dep.Path, Errors: dep.Errors}, nil
			})
		}
		build.OnResolve(api.OnResolveOptions{Filter: `^\.\./mutex/instance\.js$`, Namespace: "file"}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
			server := filepath.Dir(args.ResolveDir)
			if filepath.Base(args.ResolveDir) != "services" || !pluginServer(server, "app-plugin-concurrency") {
				return api.OnResolveResult{}, nil
			}
			return api.OnResolveResult{Path: "@nocobase/app-plugin-concurrency/server", Namespace: "tsroutes", PluginData: server}, nil
		})
		build.OnResolve(api.OnResolveOptions{Filter: `^@nocobase/app-plugin-(concurrency/server|(agents|demo-mode)/server/tokens|(approvals|table-views)/server(/tokens)?|authorization(/server)?)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
			if args.PluginData == "dependency-owner" {
				return api.OnResolveResult{}, nil
			}
			entry := build.Resolve(args.Path, api.ResolveOptions{ResolveDir: args.ResolveDir, Kind: args.Kind, PluginData: "dependency-owner"})
			if len(entry.Errors) != 0 {
				return api.OnResolveResult{Errors: entry.Errors}, nil
			}
			return api.OnResolveResult{Path: args.Path, Namespace: "tsroutes", PluginData: filepath.Dir(entry.Path)}, nil
		})
		build.OnResolve(api.OnResolveOptions{Filter: `^better-auth/(api|plugins(/generic-oauth)?)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
			if args.PluginData == "dependency-owner" {
				return api.OnResolveResult{}, nil
			}
			owner := build.Resolve("@nocobase/app-plugin-authentication/server", api.ResolveOptions{ResolveDir: args.ResolveDir, Kind: args.Kind, PluginData: "dependency-owner"})
			if len(owner.Errors) != 0 {
				return api.OnResolveResult{Errors: owner.Errors}, nil
			}
			module := "@better-auth/core/api"
			if args.Path != "better-auth/api" {
				module = "better-auth/plugins/generic-oauth"
			}
			entry := build.Resolve(module, api.ResolveOptions{ResolveDir: filepath.Dir(owner.Path), Kind: args.Kind, PluginData: "dependency-owner"})
			return api.OnResolveResult{Path: entry.Path, Errors: entry.Errors}, nil
		})
		build.OnResolve(api.OnResolveOptions{Filter: `^@nocobase/app-plugin-authentication(/server)?$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
			if args.PluginData == "dependency-owner" {
				return api.OnResolveResult{}, nil
			}
			entry := build.Resolve("@nocobase/app-plugin-authentication/server", api.ResolveOptions{ResolveDir: args.ResolveDir, Kind: args.Kind, PluginData: "dependency-owner"})
			if len(entry.Errors) != 0 {
				return api.OnResolveResult{}, nil
			}
			return api.OnResolveResult{Path: "@nocobase/app-plugin-authentication/server", Namespace: "tsroutes", PluginData: filepath.Dir(entry.Path)}, nil
		})
		build.OnResolve(api.OnResolveOptions{Filter: `^@nocobase/(app-plugin-notification|mailer)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
			if args.PluginData == "dependency-owner" {
				return api.OnResolveResult{}, nil
			}
			entry := build.Resolve(args.Path, api.ResolveOptions{ResolveDir: args.ResolveDir, Kind: args.Kind, PluginData: "dependency-owner"})
			return api.OnResolveResult{Path: args.Path, Namespace: "tsroutes", PluginData: filepath.Dir(entry.Path), Errors: entry.Errors}, nil
		})
		build.OnResolve(api.OnResolveOptions{Filter: `^\.\./config/index\.js$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
			if filepath.Base(args.ResolveDir) != "mailers" {
				return api.OnResolveResult{}, nil
			}
			return api.OnResolveResult{Path: "@nocobase/app-server/config", Namespace: "tsroutes", PluginData: filepath.Join(args.ResolveDir, "../config")}, nil
		})
		build.OnResolve(api.OnResolveOptions{Filter: `^@nocobase/app-plugin-notification/server$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
			if args.PluginData == "templates" {
				return api.OnResolveResult{}, nil
			}
			if args.Namespace != "tsroutes" {
				return api.OnResolveResult{Path: args.Path, Namespace: "tsroutes", PluginData: args.ResolveDir}, nil
			}
			entry := build.Resolve(args.Path, api.ResolveOptions{ResolveDir: args.ResolveDir, Kind: args.Kind, PluginData: "templates"})
			if len(entry.Errors) != 0 {
				return api.OnResolveResult{Errors: entry.Errors}, nil
			}
			templates := build.Resolve("./templates.js", api.ResolveOptions{ResolveDir: filepath.Dir(entry.Path), Kind: args.Kind})
			return api.OnResolveResult{Path: templates.Path, Errors: templates.Errors}, nil
		})
		build.OnResolve(api.OnResolveOptions{Filter: `^(@nocobase/app-server/config|nocobase-tsroutes:(definition|registration-state|plugin-source|cli-registrations))$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
			if args.PluginData == "dependency-owner" {
				return api.OnResolveResult{}, nil
			}
			name, source := "@nocobase/app-server/config", "./config-variants.js"
			if module, ok := strings.CutPrefix(args.Path, "nocobase-tsroutes:"); ok {
				if module == "definition" {
					module = "define"
				} else if !foundation {
					return api.OnResolveResult{}, nil
				}
				name, source = "@nocobase/app-server/plugins", "./"+module+".js"
			}
			owner := build.Resolve(name, api.ResolveOptions{ResolveDir: directory, Kind: args.Kind, PluginData: "dependency-owner"})
			if len(owner.Errors) != 0 {
				return api.OnResolveResult{Errors: owner.Errors}, nil
			}
			if args.Path == "@nocobase/app-server/config" {
				return api.OnResolveResult{Path: args.Path, Namespace: "tsroutes", PluginData: filepath.Dir(owner.Path)}, nil
			}
			entry := build.Resolve(source, api.ResolveOptions{ResolveDir: filepath.Dir(owner.Path), Kind: args.Kind})
			return api.OnResolveResult{Path: entry.Path, Errors: entry.Errors}, nil
		})
		build.OnResolve(api.OnResolveOptions{Filter: `^@nocobase/(i18n(/server)?|config)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
			if args.PluginData == "dependency-owner" {
				return api.OnResolveResult{}, nil
			}
			if args.Path == "@nocobase/i18n/server" && args.Namespace == "file" {
				return api.OnResolveResult{Path: "nocobase-tsroutes:i18n-server", Namespace: "tsroutes"}, nil
			}
			owner := build.Resolve("@nocobase/app-server", api.ResolveOptions{ResolveDir: directory, Kind: args.Kind, PluginData: "dependency-owner"})
			if len(owner.Errors) != 0 {
				return api.OnResolveResult{}, nil
			}
			entry := build.Resolve(args.Path, api.ResolveOptions{ResolveDir: filepath.Dir(owner.Path), Kind: args.Kind, PluginData: "dependency-owner"})
			return api.OnResolveResult{Path: entry.Path, Errors: entry.Errors}, nil
		})
		build.OnResolve(api.OnResolveOptions{Filter: `^@nocobase/authorization/core/access$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
			if args.PluginData == "dependency-owner" {
				return api.OnResolveResult{}, nil
			}
			owner := build.Resolve("@nocobase/app-plugin-authorization/server", api.ResolveOptions{ResolveDir: directory, Kind: args.Kind, PluginData: "dependency-owner"})
			if len(owner.Errors) != 0 {
				return api.OnResolveResult{Errors: owner.Errors}, nil
			}
			entry := build.Resolve(args.Path, api.ResolveOptions{ResolveDir: filepath.Dir(owner.Path), Kind: args.Kind, PluginData: "dependency-owner"})
			return api.OnResolveResult{Path: entry.Path, Errors: entry.Errors}, nil
		})
		build.OnResolve(api.OnResolveOptions{Filter: `^(@nocobase/(service-provider|repository-input|authorization/core)|zod(/v4/core)?)$`, Namespace: "tsroutes"}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
			resolve := func(name, dir string) api.ResolveResult {
				return build.Resolve(name, api.ResolveOptions{ResolveDir: dir, Kind: args.Kind, PluginData: "dependency-owner"})
			}
			input := resolve(args.Path, directory)
			owners := []string{"@nocobase/app-server"}
			switch args.Path {
			case "@nocobase/authorization/core":
				owners = []string{"@nocobase/app-plugin-authorization/server"}
			case "@nocobase/repository-input":
				owners = []string{"@nocobase/db", "@nocobase/authorization/core"}
			}
			for _, name := range owners {
				if len(input.Errors) == 0 {
					break
				}
				if owner := resolve(name, directory); len(owner.Errors) == 0 && owner.Namespace == "file" {
					input = resolve(args.Path, filepath.Dir(owner.Path))
				}
			}
			return api.OnResolveResult{Path: input.Path, Errors: input.Errors}, nil
		})
		build.OnResolve(api.OnResolveOptions{Filter: `^(nocobase-tsroutes:(bridge|schema|schema-hash|queue|realtime|broker|table-settings|binary|print|workflow)|node:(path|crypto|fs/promises|async_hooks|timers/promises|util|util/types)|carbone|path|@nocobase/app-server/(router|plugins|i18n|queue|realtime|jobs|message-broker|id-generator|logging|sample-data)|@nocobase/(db|jobs|queue|message-broker|app-plugin-authentication|app-plugin-authorization|app-plugin-mail/server)|hono|hono/body-limit|hono-openapi)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
			if args.Path == "node:async_hooks" && pluginServer(filepath.Dir(args.Importer), "app-plugin-template-print") {
				return api.OnResolveResult{Path: "nocobase-tsroutes:print-scope", Namespace: "tsroutes"}, nil
			}
			if args.Path == "@nocobase/db" && args.Namespace == "file" && args.PluginData != "dependency-owner" {
				return api.OnResolveResult{Path: "nocobase-tsroutes:plugin-db", Namespace: "tsroutes"}, nil
			}
			if args.PluginData == "dependency-owner" || args.Path == "hono" && args.Importer == "nocobase-tsroutes:bridge" {
				return api.OnResolveResult{}, nil
			}
			return api.OnResolveResult{Path: args.Path, Namespace: "tsroutes"}, nil
		})
		build.OnLoad(api.OnLoadOptions{Filter: `.*`, Namespace: "tsroutes"}, func(args api.OnLoadArgs) (api.OnLoadResult, error) {
			source := sources[args.Path]
			if args.Path == "node:crypto" && !verify && !push && !scheduling && !departments && !notice && !mailCore && !knowledge {
				if dep := build.Resolve("@nocobase/lifecycle", api.ResolveOptions{ResolveDir: directory, Kind: api.ResolveJSImportStatement}); len(dep.Errors) == 0 || filepath.Base(filepath.Dir(directory)) == "app-plugin-notification-providers" {
					source += `export { createHash, createHmac, timingSafeEqual } from 'nocobase-tsroutes:workflow';`
				}
			}
			resolveDir, _ := args.PluginData.(string)
			if resolveDir == "" {
				resolveDir = directory
			}
			return api.OnLoadResult{Contents: &source, ResolveDir: resolveDir, Loader: api.LoaderJS}, nil
		})
		build.OnLoad(api.OnLoadOptions{Filter: `\.[cm]?[jt]sx?$`, Namespace: "file"}, func(args api.OnLoadArgs) (api.OnLoadResult, error) {
			source, err := os.ReadFile(args.Path)
			if err != nil {
				return api.OnLoadResult{}, err
			}
			text := string(source)
			base, dir := filepath.Base(args.Path), filepath.Dir(args.Path)
			if approvals {
				module, err := approvalsSource(directory, args.Path, text)
				if err != nil {
					return api.OnLoadResult{}, err
				}
				if module != "" {
					return api.OnLoadResult{Contents: &module, ResolveDir: dir, Loader: api.LoaderTS}, nil
				}
			}
			if discovery {
				module, err := authenticationSource(directory, args.Path, text)
				if err != nil {
					return api.OnLoadResult{}, err
				}
				if module != text {
					if !strings.Contains(module, "import.meta") {
						return api.OnLoadResult{Contents: &module, ResolveDir: dir, Loader: api.LoaderTS}, nil
					}
					text = module
				}
			}
			if roles {
				module, err := authorizationSource(directory, args.Path, text)
				if err != nil {
					return api.OnLoadResult{}, err
				}
				if module != text {
					if !strings.Contains(module, "import.meta") {
						return api.OnLoadResult{Contents: &module, ResolveDir: dir, Loader: api.LoaderTS}, nil
					}
					text = module
				}
			}
			if knowledge {
				module, err := knowledgeSource(directory, args.Path, text)
				if err != nil {
					return api.OnLoadResult{}, err
				}
				if module != "" {
					if !strings.Contains(module, "import.meta") {
						return api.OnLoadResult{Contents: &module, ResolveDir: dir, Loader: api.LoaderTS}, nil
					}
					text = module
				}
			}
			if mailCore {
				module, err := mailSource(directory, args.Path, text)
				if err != nil { return api.OnLoadResult{}, err }
				if module != "" { return api.OnLoadResult{Contents: &module, ResolveDir: dir, Loader: api.LoaderTS}, nil }
			}
			if notice && (base == "page-token.ts" || base == "page-token.js") && pluginServer(filepath.Dir(dir), "app-plugin-notification") {
				text = `import { utf8Buffer as Buffer } from 'nocobase-tsroutes:binary';` + text
				return api.OnLoadResult{Contents: &text, ResolveDir: dir, Loader: api.LoaderTS}, nil
			}
			if users || notice && (base == "store-config.ts" || base == "store-config.js") {
				module, err := usersSource(dir, base, text)
				if err != nil {
					return api.OnLoadResult{}, err
				}
				if module != text {
					return api.OnLoadResult{Contents: &module, ResolveDir: dir, Loader: api.LoaderTS}, nil
				}
			}
			if departments {
				module, err := departmentUserModule(dir, base, text)
				if err != nil {
					return api.OnLoadResult{}, err
				}
				if module != text {
					return api.OnLoadResult{Contents: &module, ResolveDir: dir, Loader: api.LoaderTS}, nil
				}
			}
			if organization && filepath.Base(dir) == "services" && pluginServer(filepath.Dir(dir), "app-plugin-organization") && (base == "write-lock.ts" || base == "write-lock.js") {
				start := strings.Index(text, "export function isLockTimeout(")
				end := strings.Index(text, "async function reserveWriter(")
				if start < 0 || end <= start {
					return api.OnLoadResult{}, fmt.Errorf("unsupported organization write lock module")
				}
				text = text[start:end] + `export { lockOrganization } from 'nocobase-tsroutes:organization';`
				return api.OnLoadResult{Contents: &text, ResolveDir: dir, Loader: api.LoaderTS}, nil
			}
			if (base == "clock.ts" || base == "clock.js") && filepath.Base(dir) == "data" && pluginServer(filepath.Dir(dir), "app-plugin-demo-mode") {
				text = strings.Replace(text, "import { createHash } from 'node:crypto';", "import { schemaHash } from 'nocobase-tsroutes:schema-hash';", 1)
				text = strings.Replace(text, "createHash('sha256').update(`${seed}:${key}`).digest().readUInt32BE(0)", "Number.parseInt(schemaHash(`${seed}:${key}`), 16)", 1)
				return api.OnLoadResult{Contents: &text, ResolveDir: dir, Loader: api.LoaderTS}, nil
			}
			if demo && strings.HasPrefix(args.Path, directory+string(filepath.Separator)) {
				module, err := demoModule(directory, args.Path, text)
				if err != nil {
					return api.OnLoadResult{}, err
				}
				if module != text {
					return api.OnLoadResult{Contents: &module, ResolveDir: dir, Loader: api.LoaderTS}, nil
				}
			}
			if keys {
				module, err := keyModule(dir, base, text)
				if err != nil {
					return api.OnLoadResult{}, err
				}
				if module != text {
					return api.OnLoadResult{Contents: &module, ResolveDir: dir, Loader: api.LoaderTS}, nil
				}
			}
			if fileSDK && pluginServer(dir, "app-plugin-file") {
				switch strings.TrimSuffix(base, filepath.Ext(base)) {
				case "repository":
					// Disk inventory scans require the host's metadata stores. The SDK receives only its own collections.
					start := strings.Index(text, "  async localDiskUsage(")
					end := strings.Index(text, "  repository(\n")
					if start < 0 || end <= start { return api.OnLoadResult{}, errors.New("missing file repository API") }
					text = `import { Buffer } from 'nocobase-tsroutes:file-repository';` + text[:start] + text[end:]
					text = strings.Replace(text, `import { listCollectionMetadata } from './collection-metadata.js';`, "", 1)
				case "routes":
					text = strings.Replace(text, `import { guardMultipart, multipartBoundary }`, `import { guardMultipart, Request, Response, TransformStream, TextEncoderStream } from 'nocobase-tsroutes:file-repository'; import { multipartBoundary }`, 1)
				case "multipart-guard":
					start := strings.Index(text, "export function multipartBoundary(")
					end := strings.Index(text, "export function guardMultipart(")
					if start < 0 || end <= start { return api.OnLoadResult{}, errors.New("missing multipart parser") }
					text = text[start:end]
				}
				return api.OnLoadResult{Contents: &text, ResolveDir: dir, Loader: api.LoaderTS}, nil
			}
			if files && pluginServer(dir, "app-plugin-file") {
				switch strings.TrimSuffix(base, filepath.Ext(base)) {
				case "index":
					// This instance manages storage. Repository exposures belong to their consumer's VM.
					exports, _, ok := strings.Cut(text, "export {\n  ServerFileRepositoryManager,")
					if !ok {
						return api.OnLoadResult{}, errors.New("missing file plugin exports")
					}
					text = exports
				case "repository":
					start := strings.Index(text, "export class ServerFileRepositoryManager")
					end := strings.Index(text, "Reports which file Collections keep objects")
					count := strings.Index(text, "function toCount(")
					if start < 0 || end <= start || count <= end {
						return api.OnLoadResult{}, errors.New("cannot isolate file usage registry")
					}
					stop := strings.LastIndex(text[:end], "/**")
					if stop <= start {
						return api.OnLoadResult{}, errors.New("missing file usage methods")
					}
					text = `import { FileUsageRegistry } from './usages.js';` + text[start:stop] + "}\n" + text[count:]
				case "storage":
					start := strings.Index(text, "const credentials = definition.credentials;")
					end := strings.Index(text, "const timeout = definition.timeout;")
					if start < 0 || end <= start {
						return api.OnLoadResult{}, errors.New("missing OSS credential validation")
					}
					text = `import { setTimeout, clearTimeout } from 'nocobase-tsroutes:files';
const Buffer = {byteLength: value => new TextEncoder().encode(value).byteLength};
` + text[:start] + `if (definition.credentialStatus === 'invalid') problems.push('CREDENTIALS_INVALID');
else if (definition.credentialStatus !== 'valid') problems.push('CREDENTIALS_MISSING');
` + text[end:]
				}
				if !strings.Contains(text, "import.meta") {
					return api.OnLoadResult{Contents: &text, ResolveDir: dir, Loader: api.LoaderTS}, nil
				}
			}
			if notice || scheduling || keys {
				module := strings.TrimSuffix(base, filepath.Ext(base))
				original := text
				switch {
				case module == "app-config" && filepath.Base(dir) == "config":
					start := strings.Index(text, "export class AppConfigRevisionConflictError ")
					end := strings.Index(text, "const noRules =")
					if start < 0 || end <= start {
						return api.OnLoadResult{}, errors.New("cannot isolate configuration revision conflict")
					}
					text = `import { ConfigRevisionConflictError } from '@nocobase/config';` + text[start:end]
				case module == "schemas" && pluginServer(filepath.Dir(dir), "app-plugin-scheduler"):
					text = `import { utf8Buffer as Buffer } from 'nocobase-tsroutes:binary';` + text
				case (module == "redact" || module == "governor") && pluginServer(dir, "app-plugin-scheduler"):
					text = `const Buffer = { byteLength: value => new TextEncoder().encode(value).byteLength };` + text
				}
				if text != original {
					return api.OnLoadResult{Contents: &text, ResolveDir: dir, Loader: api.LoaderTS}, nil
				}
			}
			if configuration && (base == "keyring.ts" || base == "keyring.js") && filepath.Base(filepath.Dir(dir)) == "secrets" {
				// Only the public envelope check is needed by the rotation descriptor. Do not bundle key operations.
				constants := strings.Index(text, "export const SECRETS_ENVELOPE_PREFIX")
				check := strings.Index(text, "export function isSealedSecret(")
				end := strings.Index(text, "function deriveKey(")
				parser := strings.Index(text, "const BASE64URL =")
				if constants < 0 || check <= constants || end <= check || parser <= end {
					return api.OnLoadResult{}, errors.New("cannot isolate secrets envelope check")
				}
				head, _, ok := strings.Cut(text[constants:check], "const KEY_BYTES")
				if !ok {
					return api.OnLoadResult{}, errors.New("missing secrets envelope constants")
				}
				text = `import { SecretsError } from './errors.js';
import { decode } from 'nocobase-tsroutes:binary';
const Buffer = { from(value) {
  const raw = value.replaceAll('-', '+').replaceAll('_', '/');
  return decode(raw.padEnd(Math.ceil(raw.length / 4) * 4, '='));
} };
` + head + text[check:end] + text[parser:]
				return api.OnLoadResult{Contents: &text, ResolveDir: dir, Loader: api.LoaderTS}, nil
			}
			if configuration && (base == "app-config.ts" || base == "app-config.js") && filepath.Base(dir) == "config" {
				start := strings.Index(text, "export function configItemActions(")
				end := strings.Index(text, "export class AppConfigRevisionConflictError ")
				if start < 0 || end <= start {
					return api.OnLoadResult{}, errors.New("cannot isolate configItemActions")
				}
				text = text[start:end]
				return api.OnLoadResult{Contents: &text, ResolveDir: dir, Loader: api.LoaderTS}, nil
			}
			if push && (base == "service.ts" || base == "service.js") && pluginServer(dir, "app-plugin-notification-web-push") {
				text = `const Buffer = { byteLength: value => new TextEncoder().encode(value).byteLength };` + "\n" + text
				return api.OnLoadResult{Contents: &text, ResolveDir: dir, Loader: api.LoaderTS}, nil
			}
			if verify && (base == "verification.ts" || base == "verification.js") && filepath.Base(dir) == "services" && pluginServer(filepath.Dir(dir), "app-plugin-verification") {
				text = `import { Buffer } from 'nocobase-tsroutes:verification';` + "\n" + text
				return api.OnLoadResult{Contents: &text, ResolveDir: dir, Loader: api.LoaderTS}, nil
			}
			if (base == "store.ts" || base == "store.js") && pluginServer(dir, "app-plugin-message-broker") {
				text = `const Buffer = { from: bytes => new Uint8Array(bytes) };` + "\n" + text
				return api.OnLoadResult{Contents: &text, ResolveDir: dir, Loader: api.LoaderTS}, nil
			}
			if explorer && (base == "explorer.ts" || base == "explorer.js") && pluginServer(dir, "app-plugin-database-explorer") {
				text = `import { setTimeout, clearTimeout } from 'nocobase-tsroutes:explorer';` + "\n" + text
				return api.OnLoadResult{Contents: &text, ResolveDir: dir, Loader: api.LoaderTS}, nil
			}
			if explorer && (base == "cursor.ts" || base == "cursor.js") && filepath.Base(dir) == "shared" && filepath.Base(filepath.Dir(dir)) == "inspector" {
				text = "import { utf8Buffer as Buffer } from 'nocobase-tsroutes:binary';\n" + text
				return api.OnLoadResult{Contents: &text, ResolveDir: dir, Loader: api.LoaderTS}, nil
			}
			if ((base == "resource-key.ts" || base == "resource-key.js") && pluginServer(dir, "app-plugin-concurrency")) ||
				((base == "messages.ts" || base == "messages.js") && filepath.Base(dir) == "route-kit" && pluginServer(filepath.Dir(dir), "app-plugin-notification-in-app")) {
				text = `import { utf8Buffer as Buffer } from 'nocobase-tsroutes:binary';` + "\n" + text
				return api.OnLoadResult{Contents: &text, ResolveDir: filepath.Dir(args.Path), Loader: api.LoaderTS}, nil
			}
			if !strings.Contains(text, "import.meta") {
				return api.OnLoadResult{}, nil
			}
			loader := api.LoaderJS
			switch filepath.Ext(args.Path) {
			case ".ts", ".mts", ".cts":
				loader = api.LoaderTS
			case ".tsx":
				loader = api.LoaderTSX
			case ".jsx":
				loader = api.LoaderJSX
			}
			fileURL := (&url.URL{Scheme: "file", Path: filepath.ToSlash(args.Path)}).String()
			text = "const __nocobaseModuleDirname = " + jsString(dir) +
				", __nocobaseModuleFilename = " + jsString(args.Path) +
				", __nocobaseModuleURL = " + jsString(fileURL) + ";\n" + text
			return api.OnLoadResult{Contents: &text, ResolveDir: dir, Loader: loader}, nil
		})
	}
}

func jsString(s string) string {
	encoded, _ := json.Marshal(s)
	return string(encoded)
}
