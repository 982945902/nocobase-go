package serverplugins

import (
	"encoding/json"
	"testing"
	"time"
)

func TestBrokerBindingSubscriptionOptions(t *testing.T) {
	config := func(options string) json.RawMessage {
		return json.RawMessage(`{"adapter":"inMemory","subscriptions":{"orderShipments":` + options + `}}`)
	}
	bind := func(options string) (brokerBackend, error) {
		var backend brokerBackend
		err := json.Unmarshal(config(options), &backend)
		return backend, err
	}
	backend, err := bind(`{"topic":"orderEvents","ordered":true,"concurrency":4,"retryDelay":250}`)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := backend.bind(exampleBrokerGrant)
	if err != nil {
		t.Fatal(err)
	}
	sub := binding.Subscriptions["orderShipments"]
	if sub.Topic != "orderEvents" || !sub.Ordered || sub.Concurrency != 4 || sub.RetryDelay != 250*time.Millisecond || sub.MaxAttempts != 3 {
		t.Fatalf("unexpected configured subscription: %+v", sub)
	}
	if defaultSub := binding.Subscriptions["paymentEvents"]; defaultSub.Ordered || defaultSub.Concurrency != 1 {
		t.Fatalf("unexpected subscription defaults: %+v", defaultSub)
	}
	for _, options := range []string{
		`{"concurrency":0}`, `{"concurrency":-2}`, `{"concurrency":1.5}`, `{"concurrency":null}`, `{"ordered":1}`, `{"ordered":null}`,
	} {
		if backend, err := bind(options); err == nil {
			if _, err := backend.bind(exampleBrokerGrant); err == nil {
				t.Errorf("accepted invalid subscription options %s", options)
			}
		}
	}
}
