package parity

import (
	"database/sql"
	"os"
	"reflect"
	"testing"
	"time"

	"nocobase.local/server/internal/serverplugins"
)

const producerName = "@local/app-plugin-parcels"
const consumerName = "@local/app-plugin-tracking"

const parcelProducer = `
import { Hono } from 'hono';
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { defineApiRoutes } from '@nocobase/app-server/router';
import { messageBrokerServiceToken } from '@nocobase/app-server/message-broker';
import { authenticationToken } from '@nocobase/app-plugin-authentication';
import { databaseManagerToken } from '@nocobase/db';
export default defineServerPlugin({packageName:'` + producerName + `',baseDir:import.meta.dirname,
  routes:[defineApiRoutes(({container}) => {
    const db = container.resolve(databaseManagerToken);
    const broker = container.resolve(messageBrokerServiceToken);
    const router = new Hono();
    router.use('/parcels/*', container.resolve(authenticationToken).required());
    router.post('/parcels/:mode', async c => {
      const mode = c.req.param('mode');
      const msg = {messageId:mode, body:{parcel:'A17'}, headers:{origin:'warehouse'}, key:'parcel.A17',
        timestamp:new Date('2025-09-01T04:03:02.001Z'),correlationId:'tracking',type:'sent',replyTo:'returns'};
      if (mode === 'foreign' || mode === 'physical') {
        try { await broker.publisher(mode === 'foreign' ? 'receipts' : 'logistics.events').publish(msg); }
        catch { return c.json({denied:true}); }
        return c.json({denied:false});
      }
      const publisher = broker.publisher('dispatch');
      if (mode === 'direct') return c.json(await publisher.publish(msg));
      const abort = new Error('rollback');
      try {
        return c.json(await db.transaction(async transaction => {
          const result = await publisher.publish(msg, {transaction});
          if (mode === 'abort') throw abort;
          return result;
        }));
      } catch (e) { if (e === abort) return c.json({aborted:true}); throw e; }
    });
    return router;
  })],
});`

const parcelConsumer = `
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { ServiceProvider } from '@nocobase/service-provider';
import { messageBrokerServiceToken } from '@nocobase/app-server/message-broker';
class Tracking extends ServiceProvider {
  name = 'tracking/delivery';
  async boot() {
    const broker = this.app.container.resolve(messageBrokerServiceToken);
    const receipts = broker.publisher('receipts');
    this.stop = broker.subscription('tracking', {inbox:true}).consume(async (msg, ctx) => {
      if (!ctx.transaction || !(msg.timestamp instanceof Date) || msg.timestamp.toISOString() !== '2025-09-01T04:03:02.001Z' ||
          msg.headers.origin !== 'warehouse' || msg.correlationId !== 'tracking' || msg.key !== 'parcel.A17' ||
          msg.replyTo !== 'returns' || msg.type !== 'sent' || msg.body.parcel !== 'A17') throw Error('incorrect delivery');
      await receipts.publish({messageId:'receipt.'+msg.messageId,body:{attempt:ctx.attempt}}, {transaction:ctx.transaction});
      if (msg.messageId === 'commit' && ctx.attempt === 1) throw Error('retry after enqueue');
    });
  }
  async shutdown() { await this.stop?.(); }
}
export default defineServerPlugin({packageName:'` + consumerName + `',baseDir:import.meta.dirname,serviceProviders:[Tracking]});`

func TestPostgresBrokerMutationParity(t *testing.T) {
	upstream, packaged := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_EXTENSION_PG_DIST")
	if upstream == "" || packaged == "" || os.Getenv("NB_DATABASE_TEST_PG_HOST") == "" {
		t.Skip("requires stock applications and isolated PostgreSQL")
	}
	requirePairedPlugin(t, upstream, packaged, "@nocobase/app-plugin-message-broker")
	plugins := []providerFixture{{producerName, parcelProducer}, {consumerName, parcelConsumer}}
	dir := packageProviderFixtures(t, packaged, plugins)
	t.Setenv("NB_EXTENSION_PG_DIST", dir)
	t.Setenv("NB_EXTENSION_PG_REFERENCE_DIST", originalProviderFixtures(t, upstream, plugins...))
	backend := record{"default": "local", "backends": record{"local": record{
		"adapter": "inMemory", "publishers": record{"dispatch": record{"topic": "logistics.events"}},
		"subscriptions": record{"tracking": record{"topic": "logistics.events", "retryDelay": 10}},
	}}}
	grants := record{
		producerName: record{"publishers": []string{"dispatch"}},
		consumerName: record{"subscriptions": []string{"tracking"}, "publishers": []string{"receipts"}},
	}
	for _, invalid := range []record{
		{"@local/app-plugin-missing": grants[producerName]},
		{producerName: grants[consumerName], consumerName: grants[consumerName]},
		{producerName: record{"publishers": []string{"dispatch", "dispatch"}}},
		{producerName: record{"publishers": []string{"*"}}},
		{consumerName: record{"subscribe": []string{"tracking"}}},
	} {
		if _, err := serverplugins.PrepareBroker(dir, backend, invalid); err == nil {
			t.Fatalf("accepted invalid plugin broker grant %v", invalid)
		}
	}
	original, native, password, urls := postgresPairSettings(t, record{"messageBroker": backend}, record{"messageBroker": backend, "pluginBrokerGrants": grants}, "")
	for index, app := range []testApp{original, native} {
		t.Run([]string{"original", "native"}[index], func(t *testing.T) {
			db, err := sql.Open("pgx", urls[index].String())
			if err != nil {
				t.Fatal("could not open isolated broker database")
			}
			defer db.Close()
			app.post(t, "auth/sign-in/username", record{"username": "parityroot", "password": password}, "", 200)
			post := func(mode string, want record) {
				t.Helper()
				got := app.post(t, "parcels/"+mode, record{}, "", 200)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("unexpected broker %s receipt", mode)
				}
			}
			if index == 1 {
				post("foreign", record{"denied": true})
				post("physical", record{"denied": true})
			}
			post("abort", record{"aborted": true})
			post("commit", record{"messageId": "commit", "deferred": true})
			post("direct", record{"messageId": "direct", "deferred": false})
			post("direct", record{"messageId": "direct", "deferred": false})
			deadline := time.Now().Add(8 * time.Second)
			for {
				var count int
				err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM message_broker_inbox WHERE subscription='tracking' AND message_id IN ('commit','direct')`).Scan(&count)
				if err != nil || time.Now().After(deadline) {
					t.Fatalf("waiting for committed inbox rows, got %d: %v", count, err)
				}
				if count == 2 {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			var committed, retried, direct, total int
			err = db.QueryRowContext(t.Context(), `SELECT
				count(*) FILTER (WHERE publisher='dispatch' AND message_id='commit' AND sent_at IS NOT NULL),
				count(*) FILTER (WHERE publisher='receipts' AND message_id='receipt.commit' AND convert_from(body,'UTF8')::jsonb->>'attempt'='2'),
				count(*) FILTER (WHERE publisher='receipts' AND message_id='receipt.direct' AND convert_from(body,'UTF8')::jsonb->>'attempt'='1'), count(*)
				FROM message_broker_outbox WHERE publisher IN ('dispatch','receipts','logistics.events')`).Scan(&committed, &retried, &direct, &total)
			if err != nil || committed != 1 || retried != 1 || direct != 1 || total != 3 {
				t.Fatalf("unexpected outbox counts %d/%d/%d/%d: %v", committed, retried, direct, total, err)
			}
		})
	}
}
