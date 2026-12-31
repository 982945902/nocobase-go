package parity

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

const noticeOwner = "@local/app-plugin-shipment-notices"
const shipmentNotice = `
import { Hono } from 'hono';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes } from '@nocobase/app-server/router';
import { ServiceProvider } from '@nocobase/service-provider';
import { authenticationToken } from '@nocobase/app-plugin-authentication';
import { notificationServiceToken, notificationTemplateRegistryToken } from '@nocobase/app-plugin-notification/server';
const id = 'shipments.ready';
const editions = new Map();
function read(locale, channel) {
  return editions.get(locale + '/' + channel) ?? {revision:0, defaults:{title:'Parcel {{code}}',body:locale + '/' + channel},overrides:{}};
}
function compose(source, code) {
  if (source.title.includes('{{unknown}}')) throw Error('unknown variable');
  return {title:source.title.replace('{{code}}', code),body:source.body};
}
class Notices extends ServiceProvider {
  name = 'shipments/notices';
  async boot() {
    this.release = this.app.container.resolve(notificationTemplateRegistryToken).register({
      id, contributor:'` + noticeOwner + `', name:'Ready',category:'Shipping',trigger:'Packed',recipients:'Customer',
      businessRule:'On request', languagePolicy:'One message',locales:['en-US','ja-JP'],localeMode:'combined',
      variables:[{name:'code',description:'Parcel code'}],channelSelection:'sender',channels:['in-app','email','sms'],
      applicationTemplate:{byChannel:true,async read(locale, channel) { return read(locale,channel); },
        async save(locale, overrides, revision, actor, channel) {
          const old = read(locale,channel);
          if (old.revision !== revision) return 'conflict';
          if (!actor?.userId || overrides.title === 'denied') return 'invalid';
          editions.set(locale + '/' + channel, {...old,overrides,revision:revision+1,actor:actor.userId});
          return 'saved';
        },sample(locale, source) { return compose(source,'SAMPLE'); }},
      async content({locale,channelType,data}) {
        const edition = read(locale,channelType);
        return compose({...edition.defaults,...edition.overrides},data.code);
      },
    });
  }
  async shutdown() { this.release?.(); }
}
export default defineServerPlugin({packageName:'` + noticeOwner + `',baseDir:import.meta.dirname,serviceProviders:[Notices],
  routes:[defineApiRoutes(({container}) => {
    const service = container.resolve(notificationServiceToken);
    const router = new Hono();
    router.use('/shipments/*', container.resolve(authenticationToken).required());
    router.post('/shipments/transient', async c => {
      const {channel,fields} = await c.req.json();
      const user = c.get('auth').user.id;
      const message = {to:[user,'missing-user'],title:'Ready for pickup',body:'Fixture parcel',
        category:'shipping',kind:id,source:{type:'warehouse',id:'A17'},...fields};
      try { return c.json({results:await service.sendTransient({channel,message})}); }
      catch (error) { return c.json({error:error.message}); }
    });
    router.post('/shipments/notify', async c => {
      const {channelTypes,key,empty} = await c.req.json();
      const user = c.get('auth').user.id;
      try {
        const result = await service.notify(id,{to:empty ? [] : [user,user],channelTypes,idempotencyKey:key,data:{code:'A17'}});
        return c.json({result, savedByMe:read('en-US','in-app').actor === user});
      } catch (error) { return c.json({error:error.message}); }
    });
    return router;
  })],
});`

func TestPostgresNotificationMutationParity(t *testing.T) {
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	if upstream == "" || packaged == "" || os.Getenv("NB_DATABASE_TEST_PG_HOST") == "" {
		t.Skip("requires stock applications and isolated PostgreSQL")
	}
	requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-notification-in-app")
	plugins := []providerFixture{{noticeOwner, shipmentNotice}, directNoticeFixture("notice-sender"), directNoticeFixture("notice-observer")}
	t.Setenv("NB_EXTENSION_PG_DIST", packageProviderFixtures(t, packaged, plugins))
	t.Setenv("NB_EXTENSION_PG_REFERENCE_DIST", originalProviderFixtures(t, upstream, plugins...))
	config := record{"channels": record{
		"inbox":  record{"type": "in-app"},
		"sender": record{"type": "email", "enabled": false, "mailer": "offline"},
		"relay":  record{"type": "smtp", "enabled": false, "host": "smtp.example.test", "port": 587, "auth": record{"user": "sender", "pass": "offline-only"}, "from": "sender@example.test"},
		"direct": record{"type": "resend", "enabled": false, "apiKey": "offline-only", "from": "sender@example.test"},
		"team":   record{"type": "feishu-webhook", "enabled": false, "webhookUrl": "https://open.feishu.cn/offline-only", "secret": "offline-only"},
		"robot":  record{"type": "dingtalk-webhook", "enabled": false, "webhookUrl": "https://oapi.dingtalk.com/robot/send?access_token=offline-only"},
		"group":  record{"type": "wecom-webhook", "enabled": false, "webhookUrl": "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=offline-only"},
		"text":   record{"type": "sms", "enabled": false, "service": "tencent", "signName": "Example", "tencent": record{"secretId": "offline-only", "secretKey": "offline-only", "sdkAppId": "200"}, "templates": record{"notification": record{"templateId": "offline"}}},
	}}
	grants := record{noticeOwner: record{"shipments.ready": []string{"in-app", "email", "sms"}, "$transient": record{"inbox": "in-app", "absent": "in-app"}}}
	for _, fixture := range plugins[1:] {
		grants[fixture.name] = record{"$send": record{"inbox": "in-app", "second": "in-app"}}
	}
	original, native, password, urls := postgresPairSettings(t, record{"notification": config}, record{"notification": config, "pluginNotificationGrants": grants}, "")
	var baseline record
	var databases [2]*sql.DB
	for index, app := range []testApp{original, native} {
		db, err := sql.Open("pgx", urls[index].String())
		if err != nil {
			t.Fatal("could not open shipment database")
		}
		defer db.Close()
		databases[index] = db
		t.Run([]string{"original", "native"}[index], func(t *testing.T) {
			user := mutationString(t, mutationObject(t, app.post(t, "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", 200), "user"), "id")
			const path = "notifications/kinds/shipments.ready"
			results := record{}
			check := func(step string, value, want any) {
				t.Helper()
				if !reflect.DeepEqual(value, want) {
					t.Fatalf("%s: got %v, want %v", step, value, want)
				}
			}
			call := func(step, method, suffix string, body record, status int) record {
				t.Helper()
				got := mutationRequest(t, app, step, method, path+suffix, body, "", "", status)
				if status != 200 {
					return mutationObject(t, got, "error")
				}
				results[step] = got
				return got
			}
			for _, locale := range []string{"en-US", "zh-CN", "ja-JP"} {
				req, err := http.NewRequestWithContext(t.Context(), "GET", app.url+"/main/api/notifications/channels", nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Accept-Language", locale)
				response, err := app.client.Do(req)
				if err != nil {
					t.Fatal("channel list request failed")
				}
				var channels struct {
					Data []record
					Meta struct{ ChannelTypes []record }
				}
				err = json.NewDecoder(response.Body).Decode(&channels)
				response.Body.Close()
				if err != nil || response.StatusCode != 200 {
					t.Fatalf("channel list %s HTTP %d: %v", locale, response.StatusCode, err)
				}
				var providers []record
				for _, row := range channels.Meta.ChannelTypes {
					if row["type"] != "in-app" && row["type"] != "web-push" {
						providers = append(providers, row)
					}
				}
				check("registered provider count", len(providers), 7)
				results["channel types "+locale] = providers
				count := 0
				for _, channel := range channels.Data {
					if channel["type"] == "in-app" || channel["type"] == "web-push" {
						continue
					}
					items, ok := channel["summary"].([]any)
					if !ok || len(items) == 0 {
						t.Fatal("missing provider summary", channel["type"])
					}
					raw, err := json.Marshal(items)
					if err != nil || strings.Contains(string(raw), "offline-only") {
						t.Fatal("unsafe provider summary", channel["type"])
					}
					results["summary "+locale+" "+mutationString(t, channel, "name")] = items
					count++
				}
				check("provider summaries", count, 7)
				for section, rows := range [][]record{channels.Data, channels.Meta.ChannelTypes} {
					label := ""
					for _, row := range rows {
						if row["type"] == "in-app" {
							label = mutationString(t, row, "typeLabel")
						}
					}
					if label == "" {
						t.Fatalf("missing in-app label for %s", locale)
					}
					if section == 0 {
						results[locale] = label
					} else {
						check("channel list and metadata", label, results[locale])
					}
				}
			}
			transient := func(channel string, fields record) record {
				t.Helper()
				return app.post(t, "shipments/transient", record{"channel": channel, "fields": fields}, "", 200)
			}
			counts := func() [3]int {
				t.Helper()
				var values [3]int
				if err := db.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM notification_dispatches),
					(SELECT count(*) FROM notification_deliveries), (SELECT count(*) FROM notification_delivery_attempts)`).Scan(&values[0], &values[1], &values[2]); err != nil {
					t.Fatal(err)
				}
				return values
			}
			prior := counts()
			check("transient recipient results", transient("inbox", nil)["results"], []any{
				record{"status": "accepted"},
				record{"status": "failed", "disposition": "never", "error": record{"code": "TRANSIENT_DELIVERY_FAILED", "category": "recipient", "message": "Sensitive notification was not confirmed by the provider."}},
			})
			check("missing channel", transient("absent", nil)["error"], `Notification Channel "absent" is not enabled.`)
			check("malformed recipients", transient("inbox", record{"to": []string{user, " "}})["error"], "In-app to must contain application user IDs.")
			check("malformed content", transient("inbox", record{"body": " "})["error"], "In-app title and body are required.")
			check("unknown field", transient("inbox", record{"extra": true})["error"], `Unsupported In-app message field "extra".`)
			check("missing source type", transient("inbox", record{"source": record{"id": "A17"}})["error"], "In-app source must have a type.")
			check("unsafe route", transient("inbox", record{"target": record{"type": "route", "path": "//wrong"}})["error"], "Invalid notification target: use an internal route path or a complete HTTP(S) URL.")
			if index == 1 {
				check("ungranted channel", transient("mail", nil)["error"], "transient notification channel is not granted to this plugin")
			}
			check("transient history", counts(), prior)
			var delivered int
			if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM notification_in_app_items WHERE user_id=$1 AND title='Ready for pickup' AND kind='shipments.ready' AND source_type='warehouse' AND source_id='A17'`, user).Scan(&delivered); err != nil || delivered != 1 {
				t.Fatalf("transient inbox count %d: %v", delivered, err)
			}
			kind := mutationObject(t, call("kind", "GET", "", nil, 200), "data")
			check("live template", kind["templateByChannel"], true)
			check("locale mode", kind["localeMode"], "combined")
			preview := func(step, locale, channel string, draft record) record {
				t.Helper()
				body := record{"locale": locale}
				if channel != "" {
					body["channelType"] = channel
				}
				if draft != nil {
					body["draft"] = draft
				}
				return mutationObject(t, call(step, "POST", "/preview", body, 200), "data")
			}
			before := preview("fallback", "fr-FR", "", nil)
			check("default channel", before["channelType"], "in-app")
			check("default locale", before["effectiveLocale"], "en-US")
			draft := preview("draft", "en-US", "in-app", record{"title": "Sent {{code}}", "body": " "})
			check("sample", draft["content"], record{"title": "Sent SAMPLE", "body": "en-US/in-app"})
			bad := call("bad sample", "POST", "/preview", record{"locale": "en-US", "draft": record{"title": "{{unknown}}"}}, 400)
			check("refused sample", bad["reason"], "INVALID_TEMPLATE")
			save := func(step, title string, status int) record {
				t.Helper()
				return call(step, "PUT", "/template", record{"locale": "en-US", "channelType": "in-app", "revision": 0, "overrides": record{"title": title}}, status)
			}
			check("refused save", save("invalid", "denied", 400)["reason"], "INVALID_TEMPLATE")
			check("save", save("save", "  Sent {{code}}  ", 200)["data"], true)
			check("stale", save("stale", "Lost", 409)["reason"], "TEMPLATE_CHANGED")
			check("edited content", preview("saved", "en-US", "in-app", nil)["content"], record{"title": "Sent SAMPLE", "body": "en-US/in-app"})
			check("no saved values in blank draft", preview("blank", "en-US", "in-app", record{})["content"], record{"title": "Parcel SAMPLE", "body": "en-US/in-app"})
			for _, pair := range [][2]string{{"en-US", "email"}, {"ja-JP", "in-app"}} {
				check("isolated edition", mutationObject(t, preview(pair[0]+pair[1], pair[0], pair[1], nil), "edition")["revision"], float64(0))
			}
			send := func(body record) record { t.Helper(); return app.post(t, "shipments/notify", body, "", 200) }
			check("missing choice", send(record{})["error"], "A sender-managed notification requires channelTypes.")
			check("invalid choice", send(record{"channelTypes": []string{"other"}})["error"], "Notification channelTypes must list channel types declared by the kind.")
			for _, item := range []record{{"channelTypes": []string{}}, {"channelTypes": []string{}, "key": "none"}, {"channelTypes": []string{"sms", "email", "sms"}, "empty": true, "key": "no-users"}} {
				check("empty selection", send(item)["result"], record{"kind": "shipments.ready", "skipped": []any{}})
			}
			var notificationID string
			for i, types := range [][]string{{"sms", "in-app", "email", "in-app"}, {"email", "sms", "in-app"}} {
				reply := send(record{"channelTypes": types, "key": "dispatch"})
				check("actor", reply["savedByMe"], true)
				result := mutationObject(t, reply, "result")
				check("skipped in declaration order", result["skipped"], []any{record{"userId": user, "channelType": "email", "reason": "no_channel"}, record{"userId": user, "channelType": "sms", "reason": "no_channel"}})
				receipt := mutationObject(t, result, "send")
				check("deduplication", receipt["deduplicated"], i == 1)
				if i == 0 {
					notificationID = mutationString(t, receipt, "notificationId")
				}
				check("stable dispatch", receipt["notificationId"], notificationID)
			}
			if send(record{"channelTypes": []string{"in-app"}, "key": "dispatch"})["error"] == nil {
				t.Fatal("changed selection reused key")
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				var total, sent, items int
				var fingerprint string
				err := db.QueryRowContext(t.Context(), `SELECT count(*), max(request_fingerprint) FILTER(WHERE idempotency_key='no-users'),
				 (SELECT count(*) FROM notification_deliveries WHERE notification_id=$1),
				 (SELECT count(*) FROM notification_in_app_items WHERE notification_id=$1 AND user_id=$2 AND title='Sent A17' AND body='en-US/in-app')
				 FROM notification_dispatches WHERE kind='shipments.ready'`, notificationID, user).Scan(&total, &fingerprint, &sent, &items)
				if err != nil || total != 3 || sent != 1 || time.Now().After(deadline) {
					t.Fatalf("dispatch/delivery/inbox %d/%d/%d: %v", total, sent, items, err)
				}
				if items == 1 {
					results["fingerprint"] = fingerprint
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if index == 0 {
				baseline = results
			} else {
				for step, value := range results {
					check(step, value, baseline[step])
				}
			}
		})
	}
	exerciseNotificationSend(t, original, native, password, databases)
}
