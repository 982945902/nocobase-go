package notification

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"nocobase.local/server/internal/jobs"
)

const jobsSetting = "notification.jobs"
const jobsScope = "@nocobase/app-plugin-notification"
const deliveryJobName = "notification.delivery"

type deliveryJobPayload struct {
	DeliveryID string `json:"deliveryId"`
}

type deliveryQueue struct {
	executor *jobs.Executor
	job      *jobs.JobType
	mu       sync.Mutex
	queued   map[string]struct{}
}

func (s *Service) configuredJobsName() (string, bool) {
	if cfg := s.options.AccountMailConfig; cfg != nil {
		value := cfg.Setting(jobsSetting).Value
		return text(value), value != nil
	}
	return "", false
}

// ConfigureJobs registers the delivery handler before the executor restores its queue.
// Call it during application startup before accepting notification requests.
func (s *Service) ConfigureJobs(service *jobs.Service) error {
	return s.configureJobs(service, s.process)
}

func (s *Service) configureJobs(service *jobs.Service, deliver func(context.Context, string) error) error {
	var names []string
	if name, configured := s.configuredJobsName(); configured {
		value, _, _ := s.options.AccountMailConfig.JobQueueSettings()
		section, _ := value.(map[string]any)
		backends, _ := section["backends"].(map[string]any)
		if name == "" || name == "default" || backends[name] == nil {
			return fmt.Errorf("notification.jobs names %q, which is not a jobs configuration", name)
		}
		names = []string{name}
	}
	executor, err := service.GetJobExecutor(jobsScope, names...)
	if err != nil {
		return err
	}
	queue := &deliveryQueue{executor: executor, queued: make(map[string]struct{})}
	queue.job, err = jobs.NewJobType(deliveryJobName, func(ctx context.Context, raw json.RawMessage, _ jobs.Execution) error {
		var payload deliveryJobPayload
		if err := json.Unmarshal(raw, &payload); err != nil {
			return err
		}
		if payload.DeliveryID == "" {
			return fmt.Errorf("%s requires a deliveryId", deliveryJobName)
		}
		defer queue.forget(payload.DeliveryID)
		return deliver(ctx, payload.DeliveryID)
	})
	if err != nil {
		return err
	}
	if err := executor.RegisterJob(queue.job); err != nil {
		return err
	}
	s.jobs = queue
	return nil
}

// StartJobs restores queued deliveries after route registration completes.
func (s *Service) StartJobs() error {
	if s.jobs == nil {
		return nil
	}
	return s.jobs.executor.Setup()
}

func (q *deliveryQueue) forget(id string) {
	q.mu.Lock()
	delete(q.queued, id)
	q.mu.Unlock()
}

func (s *Service) submit(ctx context.Context, id string) error {
	queue := s.jobs
	if queue == nil {
		return s.process(ctx, id)
	}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	if _, exists := queue.queued[id]; exists {
		return nil
	}
	if _, err := queue.executor.AddJob(queue.job, deliveryJobPayload{DeliveryID: id}); err != nil {
		return err
	}
	queue.queued[id] = struct{}{}
	return nil
}
