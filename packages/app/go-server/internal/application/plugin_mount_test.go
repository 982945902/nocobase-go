package application

import (
	"testing"

	"nocobase.local/server/internal/config"
)

func TestPostgresMountedPlugin(t *testing.T) {
	root, env := stageThirdPartyPlugins(t, func(owner, slug string) string {
		return `
import { Hono } from 'hono';
import { authenticationToken } from '@nocobase/app-plugin-authentication';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes } from '@nocobase/app-server/router';
export default defineServerPlugin({ packageName:'` + owner + `', baseDir:import.meta.dirname,
  routes:[defineApiRoutes(async ({container}) => {
    const router = new Hono();
    router.use('/shipping/*', container.resolve(authenticationToken).required());
    router.mount('/shipping', async (request, id) => {
      const url = new URL(request.url);
      if (url.pathname.endsWith('/status')) return;
      if (request.headers.has('cookie') || request.headers.has('authorization')) throw Error('credentials exposed');
      const input = request.method === 'POST' ? await request.json() : {};
      return Response.json({id, code:input.code, q:url.searchParams.get('q')});
    }, { replaceRequest:false, optionHandler: c => c.var.auth.user.id });
    router.get('/shipping/status', c => c.json({fallback:true}));
    return router;
  })],
});`
	}, "shipping")
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: env})
	if err != nil {
		t.Fatal(err)
	}
	app, err := Start(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := app.Close(); err != nil {
			t.Error(err)
		}
	}()
	request := pluginRequests(t, &app)
	for _, path := range []string{"shipping", "shipping/", "shipping/order/2", "shipping/status"} {
		request(nil, "GET", path, "", 401, nil)
	}
	var login struct{ User struct{ ID string } }
	admin := request(nil, "POST", "auth/sign-in/username", `{"username":"testroot","password":"`+env["INITIAL_ADMIN_PASSWORD"]+`"}`, 200, &login)
	for _, path := range []string{"shipping", "shipping/", "shipping/order/2"} {
		var reply struct{ ID, Code, Q string }
		request(admin, "POST", path+"?q=a%20b", `{"code":"sample"}`, 200, &reply)
		if reply.ID == "" || reply.ID != login.User.ID || reply.Code != "sample" || reply.Q != "a b" {
			t.Fatal("mounted plugin did not receive the requesting principal, query and body")
		}
	}
	var reply struct{ Fallback bool }
	request(admin, "GET", "shipping/status", "", 200, &reply)
	if !reply.Fallback {
		t.Fatal("mount swallowed the next declared endpoint")
	}
	request(admin, "GET", "shippingElse", "", 404, nil)
}
