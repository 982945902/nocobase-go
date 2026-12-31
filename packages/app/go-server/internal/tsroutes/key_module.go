package tsroutes

import (
	"errors"
	"path/filepath"
	"strings"
)

// The host owns Better Auth, credential material, inspector identities and the
// protected system permission sets. Only load the provider sections that can
// run against the request-scoped public metadata adapter.
func keyModule(dir, base, text string) (string, error) {
	name := strings.TrimSuffix(base, filepath.Ext(base))
	if filepath.Base(dir) == "providers" && pluginServer(filepath.Dir(dir), "app-plugin-api-keys") && name == "index" {
		text = strings.Replace(text, "  private readonly plugin = apiKey();", "", 1)
		start := strings.Index(text, "    if (container.has(authenticatorTypesToken))")
		job := strings.Index(text, "    if (container.has(jobExecutorServiceToken))")
		stop := strings.Index(text, "    if (container.has(authorizationToken))\n      container.resolve(authorizationToken).use(")
		lifecycle := strings.Index(text, "  public override async start()")
		if start < 0 || job <= start || stop <= job || lifecycle <= stop {
			return "", errors.New("unsupported API key provider layout")
		}
		text = text[:start] + "    registerApiKeySettings(container.resolve(authorizationToken));\n" + text[job:stop] + "  }\n" + text[lifecycle:]
		text = strings.ReplaceAll(text, "'../member-keys.js'", "'nocobase-tsroutes:api-keys'")
		text = strings.ReplaceAll(text, "'../system-keys.js'", "'nocobase-tsroutes:api-keys'")
		return text, nil
	}
	if pluginServer(dir, "app-plugin-authorization") && name == "options" {
		start := strings.Index(text, "export function grantableAuthorizationOptions(")
		if start < 0 {
			return "", errors.New("missing grantable authorization options")
		}
		return text[start:], nil
	}
	if pluginServer(dir, "app-plugin-authentication") && name == "auth" {
		var parts []string
		for _, marker := range []string{"export const credentialRouteSecurity:", "export async function credentialHolds(", "export function isServiceAccount("} {
			start := strings.Index(text, marker)
			if start < 0 {
				return "", errors.New("missing authentication helper: " + marker)
			}
			section, _, ok := strings.Cut(text[start:], "\n/**")
			if !ok {
				return "", errors.New("missing end of authentication helper")
			}
			parts = append(parts, section)
		}
		return strings.Join(parts, "\n"), nil
	}
	if !pluginServer(dir, "app-plugin-api-keys") {
		return text, nil
	}
	switch name {
	case "index":
		first, _, ok := strings.Cut(text, "/**")
		if !ok || !strings.Contains(first, "export { default }") {
			return "", errors.New("unexpected API key exports")
		}
		return first, nil
	case "route-kit":
		return strings.Replace(text, "from 'hono/combine'", "from 'nocobase-tsroutes:api-keys'", 1), nil
	case "scoped-keys":
		// Keep the original views, rules, catalog filtering, templates and scope logic.
		// Do not include unbounded database queries or Better Auth's secret operations.
		for _, part := range [][3]string{
			{"export function configuredKeyHeaders(", "function metadataRecord(", ""},
			{"  async checkPermissions(", "  async requireWithin(", `  async checkPermissions(input) { return permissionsShape(input); }
`},
			{"  async issuedIdentity(", "  async grantable(", `  async issue(_owner, {name, description, permissions, expiresInDays}) {
    return operation('create', {name, description, permissions, expiresInDays});
  }
  async revoke() { return operation('revoke'); }
  async rotate() { return operation('rotate'); }
  async scopeRecords(_identity, input) { return operation('scopeRecords', input); }
`},
			{"  async templatePermissions(", "  async get(userId:", ""},
			{"  async rotate(\n", "  private async requireRow(", ""},
			{"  private async heldScopes(", "  private templates(", `  private async heldScopes() { return heldScopes(this.catalog(), scopeActionKey); }
  private catalog() { return operation('grantable'); }
`},
		} {
			start := strings.Index(text, part[0])
			end := strings.Index(text, part[1])
			if start < 0 || end <= start {
				return "", errors.New("unsupported API key service section: " + part[0])
			}
			text = text[:start] + part[2] + text[end:]
		}
		text = strings.Replace(text, "scopes: snapshot.unrestricted", "scopes: !identity.grantable || snapshot.unrestricted", 1)
		text = strings.Replace(text, "this.ceiling(who)", "this.ceiling({ ...who, grantable: true })", 1)
		return `import { operation, heldScopes } from 'nocobase-tsroutes:api-keys';` + text, nil
	}
	return text, nil
}
