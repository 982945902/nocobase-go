package tsroutes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"nocobase.local/server/internal/queue"
	"nocobase.local/server/internal/script"
)

const queueCleanupTimeout = 5 * time.Second

 type queueBridge struct {
 	service *queue.Service

 	mu            sync.Mutex
 	instance      script.Instance
	closing       bool
	nextID        uint64
	registrations map[uint64]queue.UnregisterHandler
}

type queueJob struct {
	Channel string
	Message json.RawMessage
	JobID   *string
}

 type queueMessage struct {
 	json.RawMessage
 	jobID string
 }

 type queueDelivery struct {
 	ID      uint64 `json:"id"`
 	Channel string `json:"channel"`
 	Message any    `json:"message"`
 }

type queueAddress struct {
	Queue string
	Key   []string
}

type queueOptions struct {
	Attempts         int64
	Backoff          any
	RemoveOnComplete any
	RemoveOnFail     any
	Concurrency      int64
	RateLimit        json.RawMessage
	Priority         int64
	Delay            float64
}

func (o queueOptions) jobOptions() queue.JobOptions {
	return queue.JobOptions{Attempts: o.Attempts, Backoff: o.Backoff,
		RemoveOnComplete: o.RemoveOnComplete, RemoveOnFail: o.RemoveOnFail}
}

func (b *queueBridge) call(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
	if method == "queue.cancellation" {
		if cause := context.Cause(ctx); cause != nil {
			return json.Marshal(cause.Error())
		}
		return json.RawMessage("null"), nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var input struct {
		Queue   string
		Key     *string
		ID      uint64
		Entries []queueJob
		Options queueOptions
	}
	if err := json.Unmarshal(payload, &input); err != nil {
		return nil, fmt.Errorf("decode %s: %w", method, err)
	}
	address := queueAddress{Queue: input.Queue}
	if input.Key != nil {
		address.Key = []string{*input.Key}
	}
	var result any
	var err error
	switch method {
	case "queue.configure":
		err = b.configure(ctx, address, input.Options)
	case "queue.publishMany":
		result, err = b.publish(ctx, address, input.Entries, input.Options)
	case "queue.consume":
		result, err = b.consume(address)
	case "queue.unregister":
		b.unregister(input.ID)
	default:
		return nil, fmt.Errorf("unsupported TS host method %q", method)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

func (b *queueBridge) configure(ctx context.Context, address queueAddress, options queueOptions) error {
	manager, err := b.service.Manager(address.Queue, address.Key...)
	if err != nil {
		return err
	}
	settings := queue.RuntimeOptions{JobOptions: options.jobOptions(), Concurrency: options.Concurrency}
	if options.RateLimit != nil {
		if err := json.Unmarshal(options.RateLimit, &settings.RateLimit); err != nil {
			return err
		}
		settings.ClearRateLimit = settings.RateLimit == nil
	}
	return manager.Configure(ctx, settings)
}

func (b *queueBridge) publish(ctx context.Context, address queueAddress, jobs []queueJob, options queueOptions) ([]queue.PublishReceipt, error) {
	producer, err := b.service.Producer(address.Queue, address.Key...)
	if err != nil {
		return nil, err
	}
	settings := queue.PublishOptions{JobOptions: options.jobOptions(), Priority: options.Priority, Delay: options.Delay}
	entries := make([]queue.PublishEntry, len(jobs))
	for i, job := range jobs {
		if job.Message == nil {
			return nil, errors.New("a queue message must serialize to JSON")
		}
		if (jobs[0].JobID == nil) != (job.JobID == nil) {
			return nil, errors.New("every job requires an ID when publishing a batch with generated IDs")
		}
 		var message any = job.Message
 		if job.JobID != nil {
 			message = queueMessage{RawMessage: job.Message, jobID: *job.JobID}
 		}
 		entries[i] = queue.PublishEntry{Channel: job.Channel, Message: message}
 	}
 	if len(jobs) > 0 && jobs[0].JobID != nil {
 		settings.JobIDProducer = func(_, _ string, message any) string {
 			return message.(queueMessage).jobID
 		}
	}
	return producer.PublishMany(ctx, entries, settings)
}

func (b *queueBridge) consume(address queueAddress) (uint64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
 	if b.closing || b.instance == nil {
 		return 0, errors.New("TS plugin is unavailable for queue consumers")
 	}
 	instance := b.instance
 	consumer, err := b.service.Consumer(address.Queue, address.Key...)
	if err != nil {
		return 0, err
	}
	b.nextID++
	id := b.nextID
	unregister, err := consumer.Consume(func(ctx context.Context, channel string, message any) error {
 		payload, err := json.Marshal(struct {
 			QueueJob queueDelivery `json:"queueJob"`
 		}{queueDelivery{id, channel, message}})
		if err != nil {
			return err
		}
		// Invoke serializes access to the plugin. Publication and registration
		// return to JS without waiting for any callback to enter this instance.
 		_, err = invokeService(ctx, instance, payload)
		if errors.Is(err, script.ErrPoisoned) {
			return errors.Join(queue.ErrNoRetry, err)
		}
		return err
	})
	if err != nil {
		return 0, err
	}
	b.registrations[id] = unregister
	return id, nil
}

// Unregister removes the native handler synchronously. A snapshot already
// waiting to enter the VM must settle outside the current JS invocation.
func detach(unregister queue.UnregisterHandler) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = unregister(ctx)
}

func (b *queueBridge) unregister(id uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if unregister := b.registrations[id]; unregister != nil {
		detach(unregister)
		go func() {
			_ = unregister(context.Background())
			b.mu.Lock()
			delete(b.registrations, id)
			b.mu.Unlock()
		}()
	}
}

func (b *queueBridge) stop(ctx context.Context) error {
	b.mu.Lock()
 	b.closing = true
 	b.instance = nil
 	registrations := b.registrations
	b.registrations = nil
	b.mu.Unlock()
	for _, unregister := range registrations {
		detach(unregister)
	}
	ctx, cancel := context.WithTimeout(ctx, queueCleanupTimeout)
	defer cancel()
	for _, unregister := range registrations {
		if err := unregister(ctx); err != nil {
			return fmt.Errorf("wait for TS queue handlers: %w", err)
		}
	}
	return nil
}
