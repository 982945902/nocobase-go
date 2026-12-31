package tsroutes

import (
	_ "embed"
	"fmt"
	"path/filepath"
	"strings"
)

//go:embed demo.js
var demoModuleJS string

//go:embed demo_accounts.js
var demoAccountsJS string

//go:embed demo_configuration.js
var demoConfigurationJS string

func demoModule(directory, path, text string) (string, error) {
	rel, err := filepath.Rel(directory, path)
	if err != nil {
		return "", err
	}
	rel = filepath.ToSlash(strings.TrimSuffix(rel, filepath.Ext(rel)))
	// Fail packaging rather than silently enabling a new storage or credential path.
	var layout error
	replace := func(from, until, body string) {
		start := strings.Index(text, from)
		if start < 0 {
			layout = fmt.Errorf("unexpected demo source %s at %q", rel, from)
			return
		}
		end := len(text)
		if until != "" {
			n := strings.Index(text[start:], until)
			if n < 0 {
				layout = fmt.Errorf("unexpected demo source %s before %q", rel, until)
				return
			}
			end = start + n
		}
		text = text[:start] + body + text[end:]
	}
	const host = `import { demoCall } from 'nocobase-tsroutes:demo';
`
	switch rel {
	case "index":
		replace("export { DEMO_SERVER_TIMING_METRIC", "", "")
	case "config":
		replace("export function defineDemoModeConfig", "export function resolveDemoModeSettings", "")
	case "guard":
		return `export { demoWriteGuardToken, DemoWriteGuard } from 'nocobase-tsroutes:demo';`, nil
	case "reset-passphrase":
		return `export { hasResetPassphrase, verifyResetPassphrase } from 'nocobase-tsroutes:demo';`, nil
	case "providers/demo-mode":
		// The router-wide SQL fence, session hooks and preferences live outside any one plugin's VM.
		replace("    if (!settings.enabled) return;", "", "  }\n}")
	case "providers/demo-data":
		replace("    const optional =", "    container.instance(demoDataToken,", `    this.service = new DefaultDemoDataService({
      enabled: () => container.resolve(demoModeServiceToken).enabled,
      models: new DemoModels(),
    });
`)
		replace("new DefaultDemoConfigurationService(", "      resolveDemoModeSettings(this.app.config),", `createConfiguration(
      container.resolve(databaseManagerToken),
`)
		replace("  public override async ready()", "", "}")
		text = "import {createConfiguration} from 'nocobase-tsroutes:demo-configuration';\n" + text
	case "configuration/service":
		return demoConfigurationModule(text)
	case "management":
		replace("  const auth = context.var.auth;", "export async function canManageDemo", `  return demoCall('managementSession');
}
`)
		text = host + text
	case "route-kit/accounts":
		replace("export function createAccountSignIn", "/** Reusable DemoSignInAccountSchema", "export {createAccountSignIn} from 'nocobase-tsroutes:demo-accounts';\n")
	case "routes/accounts/sign-in", "routes/accounts/sign-in-default":
		text = strings.ReplaceAll(text, "getClientAddress(context),", "")
	case "accounts":
		replace("    const authRoot = authRootOf", "  public async signInDefault(", `    return createVisitorSession(account);
  }
`)
		replace("    return this.deps.database", "  private async candidates()", `    return demoCall('accounts.eligibleUsers');
  }
`)
		text = host + "import {createVisitorSession} from 'nocobase-tsroutes:demo-accounts';\n" + text
	case "routes/models/create-chat-completion":
		// The host writes the completed frame list as one response, without exposing a stream handle.
		replace("        const encoder = new TextEncoder();", "            headers: {", `        return new Response(
          events.map(event => 'data: ' + JSON.stringify(event) + '\n\n').join('') + 'data: [DONE]\n\n',
          {
`)
	case "data/models":
		replace("    const presented =", "  public async respond(", `    return demoCall('model.authorized');
  }
`)
		replace("    for (const answer of this.answers)", "    return { kind: 'text', text: fallbackAnswer(request) };", `    const answer = demoCall('model.answer', request);
    if (answer !== null) return normalize(answer, request);
`)
		text = host + text
	case "route-kit/models":
		replace("    await service.load();", "    if (!service.models.authorize", "")
	case "data/service":
		replace("import {", "const overall =", host+`const USER = '@user';
`)
		replace("  private dataset:", "  public async status()", `  constructor(private readonly deps) { this.models = deps.models; }
`)
		replace("    const dataset = this.dataset;", "    const stale =", `    const snapshot = demoCall('data.snapshot');
    const dataset = snapshot.id ? {id: snapshot.id, languages: snapshot.languages, accounts: lang => snapshot.accounts[lang]} : undefined;
    const row = snapshot.row;
`)
		replace("    // Only custom application counts", "    const recordCount =", `    const summary = snapshot.summary ?? {};
`)
		replace("    const counts =", "    return {", `    const counts = snapshot.custom ?? this.countsOf(summary);
`)
		replace("        enabled: this.deps.enabled() && this.runtime.available,", "  private stale(", `        enabled: this.deps.enabled() && Boolean(snapshot.service),
        service: snapshot.service ?? null,
      },
    };
  }
  async start(actor, language) { demoCall('data.import', {language}); return this.status(); }
  async reset(actor, language) { demoCall('data.reset', {language}); return this.status(); }
  async clear(actor) { demoCall('data.clear'); return this.status(); }
`)
		replace("  public async interruptedSince(", "  private countsOf(", "")
		replace("  private async row(", "", "}")
		text = strings.ReplaceAll(text, "this.running ? this.percent : (row?.percent ?? 0)", "row?.percent ?? 0")
		text = strings.ReplaceAll(text, "!this.running &&", "")
	}
	return text, layout
}
