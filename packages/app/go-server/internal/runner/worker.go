package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"nocobase.local/server/internal/agentprotocol"
)

var (
	errServerCancel   = errors.New("application requested cancellation")
	errReleased       = errors.New("application released the run")
	errPolicyRefused  = errors.New("local policy refused run")
	errLocked         = errors.New("runner lock is held")
	errCLIUnavailable = errors.New("a local application CLI executable is unavailable")
)

func (d *daemon) execute(ctx context.Context, source *link, o offer) {
	log := d.log.With("app", source.Key, "run", o.Run.ID)
	l, err := d.beginAttempt(source, o.Run.ID, false, o.Run.Attempt, o.Run.FirstSeq)
	if err != nil {
		log.Warn("could not record run claim", "error", err)
		return
	}
	defer func() { l.close(d, err) }()
	// Terminal reports use an independent, bounded context after the plugin has stopped.
	result := d.run(ctx, l, o)
	if result.reported {
		err = result.err
		return
	}
	cause := context.Cause(ctx)
	if errors.Is(cause, errReleased) || errors.Is(result.err, errReleased) || hasReason(result.err, "LEASE_LOST", "RUN_NOT_ACTIVE", "RUN_NOT_OWNED", "RUNNER_REVOKED", "RUNNER_KEY_INVALID", "RUNNER_OWNER_DISABLED") {
		return
	}
	err = result.report(l, cause)
	if err != nil {
		log.Warn("terminal report failed", "error", err)
	}
}

func (result *execution) report(l *workAttempt, cause error) error {
	route := "complete"
	body := fields{"summary": result.summary, "handledInputIds": result.handled}
	if result.handled == nil {
		body["handledInputIds"] = []string{}
	}
	if result.usage != nil {
		body["usage"] = result.usage
	}
	if len(result.repos) > 0 {
		body["repos"] = result.repos
	}
	session := result.session
	if errors.Is(cause, errServerCancel) || errors.Is(result.err, errServerCancel) {
		route = "cancelAck"
		session = result.confirmed
		delete(body, "summary")
	} else if result.err != nil || cause != nil {
		route = "fail"
		body["reason"] = result.reason
		if cause != nil {
			body["reason"] = "runnerOffline"
		} else if result.reason == "" {
			body["reason"] = "toolProcess"
		}
		if result.reason == "toolQuota" && len(result.quota) > 0 && cause == nil {
			body["quota"] = fields{"windows": result.quota}
		}
		body["detail"], _ = truncate(result.detail, 10000)
		delete(body, "summary")
	}
	if session != "" {
		body["sessionId"] = session
	}
	reportCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var state runState
	return retry(reportCtx, func(c context.Context) error { return l.post(c, route, body, &state) })
}

type execution struct {
	summary, session, confirmed, reason, detail string
	quota                                       []agentprotocol.QuotaWindow
	usage                                       []any
	reported                                    bool
	handled                                     []string
	repos                                       []fields
	err                                         error
}

func failure(reason, detail string, err error) execution {
	return execution{reason: reason, detail: detail, err: err}
}

func (d *daemon) run(ctx context.Context, l *workAttempt, o offer) (result execution) {
	p, available := d.settings.Plugins[o.Tool.Kind]
	if err := ctx.Err(); err != nil {
		return execution{err: context.Cause(ctx)}
	}
	if !d.settings.Trusted || !available {
		return failure("policyRefused", "The tool is not enabled for trusted execution.", errors.New("plugin not enabled"))
	}
	if len(o.Mounts) != 0 && !d.settings.AllowMounts {
		return failure("policyRefused", "Application-provided mounts are disabled locally.", errPolicyRefused)
	}
	if len(o.Skills) != 0 && !d.settings.AllowSkills {
		return failure("policyRefused", "Application-provided skills are disabled locally.", errPolicyRefused)
	}
	policy, err := d.store.policy(l.Key)
	advertised := d.store.runFeatures(d.settings, policy, l.RunnerID)
	for _, required := range o.Run.Requires {
		if !slices.Contains(advertised, required) {
			return failure("policyRefused", "The requested feature is unavailable.", errors.New("unsupported required feature"))
		}
	}
	if o.Run.FirstSeq < 1 || o.Run.Attempt < 1 || !o.Run.Lease.After(time.Now()) {
		return failure("leaseExpired", "The claim has no valid attempt or lease.", errors.New("invalid claim"))
	}
	if o.Tool.Model != "" && len(p.Models) > 0 && !slices.Contains(p.Models, o.Tool.Model) {
		return failure("modelUnavailable", "The model is unavailable locally.", errors.New("model unavailable"))
	}
	if err != nil || !matches(policy.Agents, o.Agent.ID, o.Agent.Name) || !matches(policy.Subjects, o.Subject.Key) {
		return failure("policyRefused", "The run is outside local operator policy.", errors.New("local policy refused run"))
	}
	path, err := d.store.executablePath(p.Path)
	if err != nil {
		return failure("cliUnavailable", "The configured plugin executable is unavailable or outside local policy.", err)
	}
	p.Path = path
	registration, err := d.store.currentRegistration(l.Key, l.RunnerID)
	if err != nil {
		return failure("policyRefused", "The local application registration is unavailable.", err)
	}
	w, err := d.store.prepare(ctx, registration, p, o)
	if errors.Is(err, errPolicyRefused) {
		return failure("policyRefused", "The workspace is outside local policy.", err)
	}
	if errors.Is(err, errLocked) {
		return failure("workspaceBusy", "Another run holds the workspace.", err)
	}
	if errors.Is(err, errCLIUnavailable) {
		return failure("cliUnavailable", "The application CLI needs a local executable.", err)
	}
	if err != nil {
		return failure("setupFailed", "Workspace preparation failed.", err)
	}
	defer func() {

		if err := w.close(); err != nil {
			d.log.Warn("workspace cleanup failed", "app", l.Key, "run", o.Run.ID)
			if !result.reported && result.err == nil {
				result.reason, result.detail, result.err = "toolProcess", "Workspace cleanup failed.", err
			}
		}
	}()
	w.secrets = append(w.secrets, l.RunnerKey)
	var state runState
	startCtx, cancel := context.WithDeadline(ctx, o.Run.Lease)
	defer cancel()
	ctx, release := context.WithCancelCause(ctx)
	defer release(nil)
	defer func() {
		if !result.reported && errors.Is(context.Cause(ctx), errReleased) {
			result.err = errReleased
		}
	}()
	if err := w.checkouts(ctx, d.settings, policy, o, l.api, release); err != nil {
		if errors.Is(err, errRepoDenied) {
			return failure("repoAccessDenied", err.Error(), err)
		}
		if errors.Is(err, errRepoUnavailable) {
			return failure("repoAccessUnavailable", err.Error(), err)
		}
		if errors.Is(err, errPolicyRefused) {
			return failure("policyRefused", "The repository is outside local policy.", err)
		}
		var reason sshFailure
		if errors.As(err, &reason) {
			return failure("checkoutFailed", reason.Error(), err)
		}
		return failure("checkoutFailed", "The run's repositories could not be prepared.", err)
	}
	if err := w.installMounts(startCtx, l.api, o); err != nil {
		return failure("setupFailed", "The run's mounts could not be prepared.", err)
	}
	if err := w.installSkills(startCtx, l.api, o); err != nil {
		return failure("setupFailed", "The run's skills could not be prepared.", err)
	}
	if err := d.store.installHostTools(ctx, w, o, l.api, release); err != nil {
		return failure("setupFailed", "The run's repository tools could not be prepared.", err)
	}
	var original any
	if o.Prompt.Session == "resume" && o.Prompt.ResumeSessionID != "" {
		original = o.Prompt.ResumeSessionID
	} else {
		o.Prompt.ResumeSessionID = ""
		o.Prompt.RecoveryContext = ""
	}
	start := fields{"workDir": w.path, "acceptsInput": true, "adapter": fields{"kind": o.Tool.Kind}, "sessionId": original}
	err = retry(startCtx, func(c context.Context) error { return l.post(c, "start", start, &state) })
	if err != nil {
		return failure("runnerOfflineBeforeStart", "The run could not be started.", err)
	}
	if state.Cancel {
		return execution{err: errServerCancel}
	}
	if state.Status != "running" || !state.Lease.After(time.Now()) {
		return execution{err: errReleased}
	}
	if o.Session.Strict && original == nil {
		return failure("sessionUnavailable", "The original session id was not reported. Restore the session or explicitly change Agent.", errors.New("missing strict session"))
	}
	return d.runTurns(ctx, l, o, w, p, state)
}

type exchange struct {
	live    liveOutput
	attempt *workAttempt
	lease   time.Time
	seq     int

	pending      map[string]bool // true after delivery to the plugin
	acknowledged map[string]bool
	handled      []string
	queue        []Input
	events       []event
	ack          []string
}

func (x *exchange) receive(inputs []Input) error {
	for _, input := range inputs {
		if input.ID == "" {
			return errors.New("application sent input without an ID")
		}
		if _, known := x.pending[input.ID]; known {
			continue
		}
		if len(x.pending) >= 10000 {
			return errors.New("too many inputs in one run")
		}
		x.pending[input.ID] = false
		x.queue = append(x.queue, input)
	}
	return nil
}

func (x *exchange) update(s runState) error {
	if s.Cancel {
		return errServerCancel
	}
	if !s.Lease.IsZero() {
		x.lease = s.Lease
	}
	return x.receive(s.Inputs)
}

func (x *exchange) flush(ctx context.Context) error {
	if len(x.events) == 0 && len(x.ack) == 0 && len(x.live.batch) == 0 {
		return nil
	}
	ctx, cancel := context.WithDeadline(ctx, x.lease)
	defer cancel()
	if err := x.flushOutput(ctx); err != nil {
		return err
	}
	if len(x.events) == 0 && len(x.ack) == 0 {
		return nil
	}
	s, err := x.attempt.deliver(ctx, x.events, x.ack, x.seq)
	if err != nil {
		return err
	}
	if s.Accepted+s.Duplicates != len(x.events) {
		return errors.New("application did not acknowledge the entire event batch")
	}
	x.events = x.events[:0]
	x.ack = x.ack[:0]
	return x.update(s)
}

func (x *exchange) markHandled(ids []string, acknowledged map[string]bool) error {
	fresh := make([]string, 0, len(ids))
	for _, id := range ids {
		if !x.pending[id] {
			return errors.New("plugin acknowledged input that was not delivered")
		}
		if acknowledged[id] {
			continue
		}
		acknowledged[id] = true
		fresh = append(fresh, id)
	}
	if len(fresh) == 0 {
		return nil
	}
	x.handled = append(x.handled, fresh...)
	x.ack = append(x.ack, fresh...)
	x.events = append(x.events, event{Seq: x.seq, At: stamp(), Type: "input", Meta: fields{"inputIds": fresh}})
	x.seq++
	return nil
}

func (x *exchange) runTurn(ctx context.Context, o offer, w *workspace, p *pluginProcess, prompt Prompt, confirmed string) (result execution) {
	l := x.attempt
	if w.git.broker == nil {
		w.redact = redactor(w.secrets)
	}
	session := prompt.ResumeSessionID
	var quota []agentprotocol.QuotaWindow
	var usage []any
	confirm := func(id string) bool {
		if id == "" {
			return true
		}
		if o.Session.Strict && id != o.Prompt.ResumeSessionID {
			return false
		}
		session, confirmed = id, id
		return true
	}
	finished := false
	defer func() {
		result.usage = usage
		result.session, _ = truncate(w.runRedactor().Replace(session), 200)
		if confirmed != "" {
			result.confirmed = result.session
		}
		if result.reason == "toolQuota" {
			result.quota = quota
		}
		if !finished {
			p.stop()
			<-p.done
		}
		if errors.Is(context.Cause(ctx), errServerCancel) || errors.Is(result.err, errServerCancel) || errors.Is(context.Cause(ctx), context.Canceled) {
			flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 1500*time.Millisecond)
			defer cancel()
			_ = x.flush(flushCtx)
			result.handled = x.handled
		}
	}()
	next := pluginCommand{OutputBlocks: o.OutputBlocks, Type: "start", Version: 1, RunID: o.Run.ID, Tool: o.Tool.Kind, Model: o.Tool.Model, Effort: o.Tool.Effort, StrictSession: o.Session.Strict, SessionScope: o.Workspace.SessionScope, ReadOnly: o.Workspace.ReadOnly, WorkDir: w.cwd(), Prompt: &prompt, Policy: o.Tool.Policy, Inputs: x.queue, SkillsDir: w.skills, CredentialFile: w.credential}
	var final *pluginMessage
	sentStart := false
	acknowledged := x.acknowledged
	leaseTick := time.NewTicker(durationMS(l.LeaseMS, 15*time.Second, time.Second, 30*time.Second))
	defer leaseTick.Stop()
	flushTick := time.NewTicker(150 * time.Millisecond)
	defer flushTick.Stop()
	var policy struct {
		IdleMS int `json:"idleTimeoutMs"`
	}
	_ = json.Unmarshal(o.Tool.Policy, &policy)
	idleDuration := durationMS(policy.IdleMS, 30*time.Minute, 100*time.Millisecond, 30*time.Minute)
	idle := time.NewTimer(idleDuration)
	defer idle.Stop()
	lease := time.NewTimer(time.Until(x.lease))
	defer lease.Stop()
	loggedFailure := func(err error) execution {
		return failure("toolProcess", "The plugin or its run protocol failed.", err)
	}
	for {
		if ctx.Err() != nil {
			return execution{err: context.Cause(ctx)}
		}
		if !x.lease.After(time.Now()) {
			return failure("leaseExpired", "The run lease expired.", context.DeadlineExceeded)
		}
		if len(x.events) >= 32 || len(x.ack) >= 32 || len(x.live.batch) >= 32 {
			if err := x.flush(ctx); err != nil {
				return loggedFailure(err)
			}
		}
		var send chan<- pluginCommand
		if final == nil {
			if next.Type == "" && len(x.queue) > 0 {
				next = pluginCommand{Type: "input", Inputs: x.queue}

			}
			if next.Type != "" {
				send = p.send
			}
		}
		select {
		case <-ctx.Done():
			return execution{err: context.Cause(ctx)}
		case <-lease.C:
			return failure("leaseExpired", "The run lease expired.", context.DeadlineExceeded)
		case <-idle.C:
			return failure("idleTimeout", "The plugin did not produce events before the idle timeout.", context.DeadlineExceeded)
		case <-leaseTick.C:
			var update runState
			req, cancel := context.WithDeadline(ctx, x.lease)
			err := shortCall(req, func(c context.Context) error { return l.post(c, "lease", fields{}, &update) })
			cancel()
			if err != nil && !transient(err) {
				return execution{err: err}
			}
			if err == nil {
				if err := x.update(update); err != nil {
					return execution{err: err}
				}
				lease.Reset(time.Until(x.lease))
			}
		case <-flushTick.C:
			if err := x.flush(ctx); err != nil {
				return loggedFailure(err)
			}
		case send <- next:
			for _, input := range next.Inputs {
				x.pending[input.ID] = true
			}
			x.queue = x.queue[len(next.Inputs):]
			next = pluginCommand{}
			sentStart = true
		case err := <-p.sendError:
			return loggedFailure(err)
		case message, ok := <-p.messages:
			if !ok {
				err := <-p.done
				finished = true
				if err != nil {
					return loggedFailure(err)
				}
				if final == nil {
					return loggedFailure(errors.New("plugin exited without a terminal result"))
				}
				if err := x.flush(ctx); err != nil {
					return loggedFailure(err)
				}
				if final.Type == "fail" {
					reason := final.Reason
					if !slices.Contains([]string{"toolProcess", "modelUnavailable", "sessionUnavailable", "toolNetwork", "toolRateLimit", "toolAuth", "toolQuota", "contextOverflow", "cliUnavailable"}, reason) {
						reason = "toolProcess"
					}
					summary, _ := truncate(w.runRedactor().Replace(final.Summary), maxEventText)
					return execution{reason: reason, detail: summary, handled: x.handled, err: errors.New("plugin reported failure")}
				}
				if len(acknowledged)+len(x.queue) != len(x.pending) {
					return loggedFailure(errors.New("plugin exited before acknowledging input"))
				}
				if o.Session.Strict && confirmed == "" {
					return failure("sessionUnavailable", "The plugin did not resume the required session.", errors.New("session mismatch"))
				}
				summary, _ := truncate(w.runRedactor().Replace(final.Summary), maxEventText)
				return execution{summary: summary, handled: x.handled}
			}
			if !sentStart || final != nil {
				return loggedFailure(errors.New("plugin message outside execution"))
			}
			idle.Reset(idleDuration)
			switch message.Type {
			case "event":
				if message.Event == nil {
					return loggedFailure(errors.New("plugin event is missing"))
				}
				if _, block := message.Event.Meta["output"]; block {
					if err := x.outputEvent(w, *message.Event, o.OutputBlocks); err != nil {
						return loggedFailure(err)
					}
					continue
				}
				e, ok := sanitizeEvent(*message.Event, x.seq, w.runRedactor())
				if !ok {
					return loggedFailure(errors.New("invalid plugin event"))
				}
				if e.Type == "status" {
					switch e.Content {
					case "sessionRecovery":
						if o.Session.Strict {
							return failure("sessionUnavailable", "The required session could not be recovered.", errors.New("strict session recovery"))
						}
						session, confirmed = "", ""
					case "started":
						id, _ := message.Event.Meta["sessionId"].(string)
						if !confirm(id) {
							return failure("sessionUnavailable", "The plugin did not resume the required session.", errors.New("session mismatch"))
						}
					}
				}
				if raw, ok := message.Event.Meta["quota"].(map[string]any); ok {
					quota = recordQuota(quota, &e, raw, w.runRedactor())
				}
				x.seq++
				x.events = append(x.events, e)
				if e.Type == "usage" {
					usage = e.Meta["usage"].([]any)
					if err := x.flush(ctx); err != nil {
						return loggedFailure(err)
					}
				}
			case "handled":
				if err := x.markHandled(message.InputIDs, acknowledged); err != nil {
					return loggedFailure(err)
				}
			case "complete", "fail":
				if message.Usage != nil {
					totals, valid := pluginUsage(message.Usage, w.runRedactor())
					if !valid {
						return loggedFailure(errors.New("invalid plugin usage"))
					}
					usage = totals
				}
				if !confirm(message.SessionID) {
					return failure("sessionUnavailable", "The plugin did not resume the required session.", errors.New("session mismatch"))
				}
				final = &message
			default:
				return loggedFailure(fmt.Errorf("unknown plugin message type"))
			}
		}
	}
}

func shortCall(ctx context.Context, fn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	return fn(ctx)
}

func retry(ctx context.Context, fn func(context.Context) error) error {
	for i := 0; ; i++ {
		err := shortCall(ctx, fn)
		if !transient(err) || i == 2 || ctx.Err() != nil {
			return err
		}
		timer := time.NewTimer(time.Duration(i+1) * 100 * time.Millisecond)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
}

func durationMS(ms int, fallback, minimum, maximum time.Duration) time.Duration {
	if ms <= 0 {
		return fallback
	}
	return max(minimum, time.Duration(min(ms, int(maximum/time.Millisecond)))*time.Millisecond)
}
