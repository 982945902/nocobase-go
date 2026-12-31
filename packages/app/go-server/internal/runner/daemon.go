package runner

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

type daemonRecord struct {
	PID int    `json:"pid"`
	ID  string `json:"id"`
	At  string `json:"startedAt"`
}

type daemon struct {
	store    Store
	settings Settings
	log      *slog.Logger
}

type link struct {
	connection
	api                  apiClient
	enabled              []string
	cap                  capacity
	active               map[string]activeRun
	ready, dead, beating bool
	nextBeat, nextClaim  time.Time
	nextUpgrade          time.Time
	nextReport           time.Time
	reporting            bool
}

type activeRun struct {
	cancel  context.CancelCauseFunc
	kind    string
	started string
	jobID   string
}

type beatResult struct {
	link *link
	data heartbeatResponse
	err  error
}
type claimResult struct {
	link *link
	data claimResponse
	err  error
}
type claimResponse struct {
	Runs []offer    `json:"runs"`
	Jobs []jobOffer `json:"jobs"`
}
type finishedRun struct {
	link *link
	id   string
}

// Run serves all local registrations until cancellation, stop or permanent revocation.
func (s Store) Run(ctx context.Context, settings Settings, log *slog.Logger) error {
	if err := settings.validate(); err != nil {
		return err
	}
	if !settings.Trusted {
		return errors.New("trusted execution must be explicitly enabled before starting the runner")
	}
	if len(settings.Plugins) == 0 && !settings.AllowBuildJobs {
		return errors.New("configure a local plugin or enable build jobs before starting the runner")
	}
	if log == nil {
		log = slog.Default()
	}
	registrations, err := s.Registrations()
	if err != nil {
		return err
	}
	links := make([]*link, 0, len(registrations))
	for _, r := range registrations {
		if r.Revoked != nil {
			continue
		}
		c, err := s.connect(r)
		if err != nil {
			return err
		}
		api, err := newAPI(r.Server, c.RunnerKey)
		if err != nil {
			return fmt.Errorf("registration %q has an invalid server: %w", r.Key, err)
		}
		defer api.http.CloseIdleConnections()
		slots := r.Slots
		if slots <= 0 {
			slots = settings.Slots
		}
		links = append(links, &link{connection: c, api: api, enabled: r.EnabledTools, cap: capacity{Slots: slots, ToolSlots: r.ToolSlots}, active: map[string]activeRun{}})
	}
	if len(links) == 0 {
		return errors.New("no active applications are registered")
	}
	if err := s.ensureWork(); err != nil {
		return err
	}
	lock, err := takeLock(filepath.Join(s.Home, "daemon.lock"))
	if errors.Is(err, errLocked) {
		return errors.New("runner daemon is already running")
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	var nonce [16]byte
	rand.Read(nonce[:])
	record := daemonRecord{PID: os.Getpid(), ID: fmt.Sprintf("%x", nonce), At: stamp()}
	file := filepath.Join(s.Home, "daemon.pid")
	if err := writeJSON(file, record); err != nil {
		return err
	}
	defer os.Remove(file)
	d := daemon{store: s, settings: settings, log: log}
	if err := d.recoverAttempts(ctx, links); err != nil {
		return err
	}
	return d.loop(ctx, links, record.ID)
}

// DaemonPID reports the PID only while a daemon holds the home lock.
func (s Store) DaemonPID() (int, error) {
	record, err := s.daemonState()
	return record.PID, err
}

func (s Store) daemonState() (daemonRecord, error) {
	var r daemonRecord
	if err := readJSON(filepath.Join(s.Home, "daemon.pid"), &r); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return r, nil
		}
		return r, err
	}
	lock, err := takeLock(filepath.Join(s.Home, "daemon.lock"))
	if errors.Is(err, errLocked) {
		return r, nil
	}
	if err == nil {
		lock.Close()
	}
	return daemonRecord{}, err
}

// Stop requests an orderly stop without signalling an unrelated process after PID reuse.
func (s Store) Stop(ctx context.Context) error {
	record, err := s.daemonState()
	if err != nil || record.ID == "" {
		return err
	}
	recordFile := filepath.Join(s.Home, "stop-"+record.ID+".json")
	if err := writeJSON(recordFile, record.ID); err != nil {
		return err
	}
	defer os.Remove(recordFile)
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			current, err := s.daemonState()
			if err != nil || current.ID != record.ID {
				return err
			}
		}
	}
}

func (d *daemon) loop(parent context.Context, links []*link, daemonID string) error {
	ctx, cancel := context.WithCancel(parent)
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	beats := make(chan beatResult, len(links))
	claims := make(chan claimResult, 1)
	finished := make(chan finishedRun, d.settings.Slots)
	reported := make(chan *link, len(links))
	var collectors sync.WaitGroup
	defer collectors.Wait()
	defer cancel()
	active := 0
	claimPending := false
	cursor := 0
	stopping := false
	stop := func() { stopping = true; cancel() }
	var update *struct {
		link   *link
		notice upgradeNotice
	}
	managed := os.Getenv("NOCOBASE_RUNNER_MANAGED") == "1" && d.store.managedExecutable()
	for {
		if !stopping {
			live := 0
			now := time.Now()
			for _, l := range links {
				if l.dead {
					continue
				}
				live++
				if now.Before(l.nextBeat) || l.beating {
					continue
				}
				l.beating = true
				body := d.heartbeat(l, active)
				go func() {
					var out heartbeatResponse
					err := shortCall(ctx, func(c context.Context) error { return l.api.post(c, "/heartbeat", body, &out) })
					beats <- beatResult{l, out, err}
				}()
			}
			if live == 0 {
				stop()
			}
			if update == nil && !claimPending && active < d.settings.Slots {
				for offset := range links {
					index := (cursor + offset) % len(links)
					l := links[index]
					if l.dead || !l.ready || now.Before(l.nextClaim) {
						continue
					}
					free, tools := d.allowance(l, active)
					if free == 0 || len(tools) == 0 && !d.settings.AllowBuildJobs {
						continue
					}
					cursor = (index + 1) % len(links)
					claimPending = true
					go func() {
						var out claimResponse
						route, timeout := "/claim", 4*time.Second
						if len(links) == 1 && l.PollMS >= 25000 {
							route, timeout = "/claim?wait=1", durationMS(l.PollMS, 25*time.Second, 25*time.Second, 30*time.Second)+4*time.Second
						}
						request, cancel := context.WithTimeout(ctx, timeout)
						defer cancel()
						err := l.api.post(request, route, fields{"free": free, "tools": tools}, &out)
						claims <- claimResult{l, out, err}
					}()
					break
				}
			}
		}
		if stopping && active == 0 && !claimPending {
			return nil
		}
		if !stopping && update != nil && !claimPending && active == 0 {
			request, done := context.WithTimeout(ctx, 2*time.Minute)
			version, err := d.store.applyUpdate(request, update.link.api, update.notice, nil)
			done()
			update.link.nextUpgrade = time.Now().Add(30 * time.Minute)
			if err != nil {
				d.log.Warn("runner self-update failed", "app", update.link.Key, "error", err)
			}
			if version != "" && err == nil {
				return ErrRestart
			}
			update = nil
		}
		select {
		case <-parent.Done():
			stop()
			parent = context.WithoutCancel(parent)
		case <-tick.C:
			if _, err := os.Stat(filepath.Join(d.store.Home, "stop-"+daemonID+".json")); err == nil {
				stop()
			}
		case l := <-reported:
			l.reporting = false
		case outcome := <-beats:
			l := outcome.link
			l.beating = false
			l.nextBeat = time.Now().Add(durationMS(l.HeartbeatMS, 15*time.Second, time.Second, time.Minute))
			if stopping || l.dead {
				continue
			}
			if outcome.err != nil {
				l.ready = false
				d.onLinkError(l, outcome.err)
				continue
			}
			l.ready = outcome.data.Compatibility == nil || outcome.data.Compatibility.Status != "upgradeRequired"
			if policy := outcome.data.Workspaces; l.ready && policy != nil && policy.IntervalMS > 0 && !l.reporting && !time.Now().Before(l.nextReport) {
				l.reporting = true
				l.nextReport = time.Now().Add(durationMS(policy.IntervalMS, time.Hour, time.Second, time.Hour))
				collectors.Go(func() {
					defer func() { reported <- l }()
					if err := d.store.collectWorkspaces(ctx, l, policy.Decisions); err != nil && ctx.Err() == nil {
						d.log.Warn("workspace report failed", "app", l.Key)
					}
				})
			}
			if notice := outcome.data.Upgrade; notice != nil && newerVersion(notice.LatestVersion, Version) && time.Now().After(l.nextUpgrade) {
				if managed && l.Key == d.settings.UpdateApp {
					update = &struct {
						link   *link
						notice upgradeNotice
					}{l, *notice}
				} else {
					d.log.Info("runner update available", "app", l.Key, "version", notice.LatestVersion)
					l.nextUpgrade = time.Now().Add(30 * time.Minute)
				}
			}
			if outcome.data.Capacity != nil {
				l.cap = *outcome.data.Capacity
			}
			if outcome.data.EnabledTools != nil {
				l.enabled = outcome.data.EnabledTools
			}
			for _, id := range outcome.data.Cancel {
				if run, ok := l.active[id]; ok {
					run.cancel(errServerCancel)
				}
			}
			for _, id := range outcome.data.Release {
				if run, ok := l.active[id]; ok {
					run.cancel(errReleased)
				}
			}
			for _, id := range outcome.data.Jobs.Cancel {
				if run, ok := l.active["job:"+id]; ok {
					run.cancel(errServerCancel)
				}
			}
			for _, id := range outcome.data.Jobs.Release {
				if run, ok := l.active["job:"+id]; ok {
					run.cancel(errReleased)
				}
			}
		case outcome := <-claims:
			claimPending = false
			l := outcome.link
			l.nextClaim = time.Now().Add(500 * time.Millisecond)
			if outcome.err != nil {
				if !stopping {
					d.onLinkError(l, outcome.err)
				}
				continue
			}
			if l.dead {
				continue
			}
			free, tools := d.allowance(l, active)
			rejected := []string{}
			for _, o := range outcome.data.Runs {
				if o.Run.ID == "" {
					continue
				}
				if _, alreadyHeld := l.active[o.Run.ID]; alreadyHeld {
					continue
				}
				if stopping || free <= 0 || tools[o.Tool.Kind] <= 0 || o.App.ID != l.App.ID {
					rejected = append(rejected, o.route())
					continue
				}
				free--
				tools[o.Tool.Kind]--
				runCtx, runCancel := context.WithCancelCause(ctx)
				l.active[o.Run.ID] = activeRun{cancel: runCancel, kind: o.Tool.Kind, started: stamp()}
				active++
				go func() {
					defer runCancel(nil)
					defer func() { finished <- finishedRun{l, o.Run.ID} }()
					d.execute(runCtx, l, o)
				}()
			}
			for _, o := range outcome.data.Jobs {
				if o.Job.ID == "" {
					continue
				}
				key := "job:" + o.Job.ID
				if _, exists := l.active[key]; exists {
					continue
				}
				if stopping || free <= 0 || !d.settings.AllowBuildJobs || o.App.ID != l.App.ID {
					rejected = append(rejected, o.route())
					continue
				}
				free--
				active++
				jobCtx, jobCancel := context.WithCancelCause(ctx)
				l.active[key] = activeRun{cancel: jobCancel, jobID: o.Job.ID, started: stamp()}
				go func() {
					defer jobCancel(nil)
					defer func() { finished <- finishedRun{l, key} }()
					d.executeJob(jobCtx, l, o)
				}()
			}
			if len(rejected) != 0 {
				d.rejectOffers(l, rejected, stopping)
			}
		case outcome := <-finished:
			delete(outcome.link.active, outcome.id)
			active--
			outcome.link.nextClaim = time.Time{}
		}
	}
}

func (d *daemon) rejectOffers(l *link, routes []string, stopping bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	reason := "policyRefused"
	if stopping {
		reason = "runnerOfflineBeforeStart"
	}
	for _, route := range routes {
		if ctx.Err() != nil {
			return
		}
		if err := l.api.post(ctx, route+"fail", fields{"reason": reason, "detail": "The runner could not admit the offered work."}, nil); err != nil {
			d.log.Warn("could not release a work offer", "app", l.Key, "error", err)
		}
	}
}

func (d *daemon) heartbeat(l *link, totalActive int) fields {
	active := make([]fields, 0, len(l.active))
	jobs := []fields{}
	for id, run := range l.active {
		if run.jobID == "" {
			active = append(active, fields{"runId": id, "startedAt": run.started})
		} else {
			jobs = append(jobs, fields{"jobId": run.jobID, "startedAt": run.started})
		}
	}
	policy, err := d.store.policy(l.Key)
	reported := policy.report()
	if err != nil {
		reported = fields{"agents": []string{}, "subjects": []string{}, "repos": []string{}}
	}
	free, tools := d.allowance(l, totalActive)
	if err != nil {
		free = 0
	}
	load := fields{"slots": max(0, min(d.settings.Slots, l.cap.Slots)), "free": free, "capacitySource": "online"}
	if len(tools) > 0 {
		loads := map[string]fields{}
		for kind, count := range tools {
			loads[kind] = fields{"slots": l.cap.Slots, "free": count}
		}
		load["tools"] = loads
	}
	registration, _ := d.store.currentRegistration(l.Key, l.RunnerID)
	features := d.store.runFeatures(d.settings, policy, l.RunnerID)
	if !policy.buildAllowed() || err != nil {
		features = slices.DeleteFunc(features, func(f string) bool { return f == "jobs.build" })
	}
	body := fields{"version": Version, "product": Product, "active": active, "jobs": jobs, "load": load, "features": features, "tools": d.settings.report(), "policy": reported, "variables": variableNames(registration)}
	if disk := diskUsage(d.store.Work); disk != nil {
		body["disk"] = disk
	}
	return body
}

func (d *daemon) allowance(l *link, active int) (int, map[string]int) {
	free := min(d.settings.Slots-active, l.cap.Slots-len(l.active))
	if free <= 0 {
		return 0, nil
	}
	used := map[string]int{}
	for _, r := range l.active {
		used[r.kind]++
	}
	tools := map[string]int{}
	for _, tool := range d.settings.report() {
		if !tool.Authenticated || (l.enabled != nil && !slices.Contains(l.enabled, tool.Kind)) {
			continue
		}
		count := free
		if limit, ok := l.cap.ToolSlots[tool.Kind]; ok {
			count = min(count, limit-used[tool.Kind])
		}
		if count > 0 {
			tools[tool.Kind] = count
		}
	}
	return free, tools
}

func (d *daemon) onLinkError(l *link, err error) {
	switch {
	case hasReason(err, "RUNNER_REVOKED", "RUNNER_KEY_INVALID"):
		l.dead = true
		for _, run := range l.active {
			run.cancel(errReleased)
		}
		r := l.Registration
		var apiErr *apiError
		errors.As(err, &apiErr)
		r.Revoked = &Revocation{At: stamp(), Reason: apiErr.Reason}
		if registrations, readErr := d.store.Registrations(); readErr == nil {
			for _, current := range registrations {
				if current.Key == r.Key && current.RunnerID == r.RunnerID {
					current.Revoked = r.Revoked
					if err := d.store.saveRegistration(current); err != nil {
						d.log.Warn("unable to retain revocation", "app", l.Key, "error", err)
					}
					break
				}
			}
		}
	case hasReason(err, "PROTOCOL_UNSUPPORTED", "RUNNER_OWNER_DISABLED"):
		l.ready = false
		for _, run := range l.active {
			run.cancel(errReleased)
		}
	default:
		d.log.Warn("runner request failed", "app", l.Key, "error", err)
	}
}
