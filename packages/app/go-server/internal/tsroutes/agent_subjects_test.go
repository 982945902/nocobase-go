package tsroutes

import (
	"testing"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/moe"
)

func TestAgentSubjectGrants(t *testing.T) {
	const source = `import { agentsToken } from '@nocobase/app-plugin-agents/server/tokens';
 import { defineServerPlugin } from '@nocobase/app-server/plugins';
 import { ServiceProvider } from '@nocobase/service-provider';
 class Subject extends ServiceProvider {
   name = 'subject-test';
   async boot() {
     this.app.container.resolve(agentsToken).subjects.register({kind:'ticket',context:{
       async assemble(_conn, claim) {
         const id: string = claim.run.subject.id;
         if (id === 'forbidden') return __nocobaseHost('console.log', { message: 'should not run' });
         return {subject:{noun:'ticket',key:id}, task:'Check', context:'', data:{id}, turn:{prompt:id}, effort:null};
       }
     }});
   }
 }
 export default defineServerPlugin({packageName:'@test/app-plugin-subject',baseDir:import.meta.dirname,serviceProviders:[Subject]});`
	entry := writeRouteFixtureWithModules(t, "../../../../templates/app-template-default/node_modules", source)
	registry := map[string]host.SubjectBinding{}
	prepare := func(kinds ...string) *Prepared {
		t.Helper()
		p, err := Prepare(t.Context(), Options{Entry: entry, Compiler: moe.Compiler{}, AgentSubjects: registry, SubjectGrants: kinds})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, kind := range []string{"*", "other", "conversation"} {
		if err := prepare(kind).Boot(t.Context()); err == nil || len(registry) != 0 {
			t.Fatal("ungranted subject registered", kind)
		}
	}
	startServiceRoutes(t, prepare("ticket"))
	if err := prepare("ticket").Boot(t.Context()); err == nil {
		t.Fatal("duplicate subject replaced the original")
	}
	invoke := func(id string) (host.SubjectBrief, error) {
		return registry["ticket"].Assemble(t.Context(), nil, host.SubjectClaim{Run: map[string]any{"subject": map[string]any{"id": id}}})
	}
	if _, err := invoke("forbidden"); err == nil {
		t.Fatal("subject context obtained unrestricted host access")
	}
	b, err := invoke("42")
	if err != nil || b.Key != "42" || b.Data["id"] != "42" || b.Effort == nil || *b.Effort != "" {
		t.Fatal("registered TypeScript context unavailable", err)
	}
}
