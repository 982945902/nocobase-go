package tsroutes

import (
	"errors"
	"path/filepath"
	"strings"
)

const AuthorizationPlugin = "@nocobase/app-plugin-authorization"

func authorizationSource(directory, path, text string) (string, error) {
	rel, err := filepath.Rel(directory, path)
	if err != nil {
		return "", err
	}
	name := strings.TrimSuffix(filepath.ToSlash(rel), filepath.Ext(rel))
	part := func(from, to string) string {
		_, tail, ok := strings.Cut(text, from)
		section, _, end := strings.Cut(tail, to)
		if !ok || !end {
			err = errors.New("missing authorization module section: " + from)
		}
		return from + section
	}
	switch name {
	case "index":
		return part("export { default }", "export {\n"), err
	case "plugin":
		text = strings.Replace(text, "import extensionGateway from './extension/http-gateway.js';", "", 1)
		return strings.Replace(text, "routes: [...routes, extensionGateway]", "routes", 1), nil
	case "database/api":
		return `import { DatabaseCollectionRegistry } from './collection-registry.js';
` + part("const hosts = new WeakMap", "  authorizeRepository<A extends") + "}\n", err
	case "providers/authorization":
		module := `import { ServiceProvider } from '@nocobase/service-provider';
import { authenticationAuthorizationToken, authenticationToken } from '@nocobase/app-plugin-authentication';
import { authorizationToken } from '../tokens.js';
import { realtimeServiceToken } from '@nocobase/app-server/realtime';
import { AUTHORIZATION_PERMISSIONS_CHANGED_TOPIC, AUTHORIZATION_GLOBAL_PERMISSIONS_CHANGED_TOPIC } from '../../shared.js';
import { installRoleAdministration, authorizationStartup } from 'nocobase-tsroutes:bridge';
import { startupAuthorization } from 'nocobase-tsroutes:authorization-start';
import { databaseManagerToken } from '@nocobase/db';
import { loggingToken } from '@nocobase/app-server/logging';
import { reportAuthorizationUi } from '../ui.js';
import { reportStoredGrants, storedGrantProblems } from '../stored-grants.js';
import { AuthorizationDeniedError } from '@nocobase/authorization/core';
import { permissionSetsPlugin } from '@nocobase/authorization/permission-sets';
const access = installRoleAdministration(AuthorizationDeniedError, permissionSetsPlugin);
` + part("export class AuthorizationProvider", "  private instance?") +
			part("  private permissionsChangedTopic?", "  private authorization(") +
			`  private authorization() { return access; }
` + part("  private warn(message:", "    // The settings routes sit behind") +
			part("    if (this.app.container.has(realtimeServiceToken))", "  /**\n   * Every provider has booted") +
			part("  public override async start()", "    const authz = this.app.container.resolve(authorizationToken);") + `    const state = authorizationStartup();
    const authz = startupAuthorization(this.app.container.resolve(authorizationToken), state);
    const options = {
      production: state.production,
      // A bare Authorization: prefix would be redacted as an HTTP credential.
      warn: (message: string) => this.warn(message.replace(/^Authorization: /, 'Authorization grants: ')),
    };
` + part("    const report = authz.ui.validate(authz);", "\n}") + "\n}"
		return module, err
	case "route-kit":
		module := `import { authenticationToken } from '@nocobase/app-plugin-authentication';
import { authorizationToken } from './tokens.js';
import { ROLE_ACTIONS, PERMISSION_SETS } from '../shared.js';
import { ApiError, apiErrorHandler } from '@nocobase/app-server/router';
import { toAuthorizationApiError, AUTHORIZATION_ERROR_DOMAIN } from './extension/http.js';
export { AUTHORIZATION_ERROR_DOMAIN };
import { roleMiddleware as every } from 'nocobase-tsroutes:bridge';
import { AuthorizationDeniedError, parseAuthorizationTitle, dataScopeTarget } from '@nocobase/authorization/core';
export { ROLE_ACTIONS };
export { roleSettingsSubmission as settingsSubmission, submitRoleMutation as submitSettingsMutation, validateRoleGrants as validateWriteGrants } from 'nocobase-tsroutes:bridge';
export { authorizationToken };
export { AuthorizationOptionsSchema, SubjectListQuery, ResolveSubjectsBody, SubjectTypeParams, TotalMetaSchema, PageMetaSchema, SubjectOptionSchema } from './extension/schemas.js';
export { AuthorizationDecisionSchema, DecideBody, BatchDecideBody, BatchDecisionSchema, InspectRecordsBody, ConfiguredAccessQuery, ConfiguredAccessSchema, ConfigurationHealthSchema, AuthorizationSnapshotSchema, ListPermissionSetsQuery, PermissionSetSchema, PermissionSetParams, PermissionSetAssignmentSchema, CreatePermissionSetBody, UpdatePermissionSetBody, AssignPermissionSetBody, AssignmentParams } from './extension/administration-schemas.js';
export { AUTHORIZATION_API_TAGS } from './extension/options.js';
export { grantableAuthorizationOptions } from './options.js';
export function authorizationOptions(host, options) { return host.options(options); }
export { auditOperationName } from './audit-operation-name.js';
export function reachedRecords(host, context, input) { return host.inspector.reached(input); }
export function storedGrantIssues(host) { return host.inspector.storedGrants(); }
export function displayedPlacement(host, type, id) { return { section: host.inspector.section(type, id) }; }
` + part("export const protectedDescription =", "export interface PermissionSetSummary") +
			part("export const PERMISSION_SETS_SETTINGS:", "export {\n  ROLE_ACTIONS,") +
			part("export function settingsRouteError(", "/** Makes the request's transaction") +
			part("export const setsCollection =", "export async function validateWriteGrants(") +
			part("export function permissionSetInput(", "export type InspectedDecision") +
			part("export async function decide(", "export async function reachedRecords(") +
			part("export function inspectorQueries(", "type DirectoryHost =") +
			part("export const inspectorGuard:", "/** Translates settings errors") +
			part("export function subjectDirectory(", "/** Lists the records shown by a rule editor") +
			part("export function requireAuthorization(", "/** A person, or a credential given the rule action:")
		return module, err
	case "extension/http":
		module := `import { ApiError } from '@nocobase/app-server/router';
` + part("import {\n  PermissionSetConflictError,", "export interface SettingsRouterEnv") +
			part("export const AUTHORIZATION_ERROR_DOMAIN =", "export function ruleAlreadyExists(") +
			part("export function toAuthorizationApiError(", "/**\n * A router for one authorization settings surface.")
		return module, err
	case "extension/options":
		return part("export const AUTHORIZATION_API_TAGS:", ";") + ";", err
	case "options":
		return keyModule(directory, filepath.Base(path), text)
	}
	if pluginServer(filepath.Dir(path), "app-plugin-authentication") && strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)) == "auth" {
		return keyModule(filepath.Dir(path), filepath.Base(path), text)
	}
	return text, nil
}
