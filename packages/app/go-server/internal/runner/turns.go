package runner

import (
	"context"
	"time"
)

// A completion conflict is not permission to replay the original prompt. Renew
// the same attempt and collect only inputs still authorized by the application.
func (x *exchange) collect(ctx context.Context) error {
	for poll := 0; poll < 2; poll++ {
		if poll != 0 {
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-time.After(time.Second):
			}
		}
		var state runState
		req, cancel := context.WithDeadline(ctx, x.lease)
		err := retry(req, func(c context.Context) error { return x.attempt.post(c, "lease", fields{}, &state) })
		cancel()
		if err != nil {
			return err
		}
		if err = x.update(state); err != nil {
			return err
		}
		if len(x.queue) > 0 {
			return nil
		}
	}
	return nil
}

func (d *daemon) runTurns(ctx context.Context, l *workAttempt, o offer, w *workspace, p Plugin, state runState) execution {
	x := exchange{attempt: l, lease: state.Lease, seq: o.Run.FirstSeq, pending: map[string]bool{}, acknowledged: map[string]bool{}}
	if err := x.receive(o.Inputs); err != nil {
		return execution{err: err}
	}
	if err := x.update(state); err != nil {
		return execution{err: err}
	}
	prompt, dirs := w.renderPrompt(o)
	if len(dirs) > 0 {
		x.events = append(x.events, event{Seq: x.seq, At: stamp(), Type: "status", Content: "Initialization prompts included for freshly prepared directories.", Meta: fields{"phase": "init", "dirs": dirs}})
		x.seq++
	}
	var result execution
	for {
		if ctx.Err() != nil {
			result.err = context.Cause(ctx)
			return result
		}
		if !x.lease.After(time.Now()) {
			result.err = errReleased
			return result
		}
		proc, err := startPlugin(ctx, p, w, l.guard)
		if err != nil {
			result.reason, result.detail, result.err = "cliUnavailable", "The configured plugin could not start.", err
			return result
		}
		previous := result.usage
		result = x.runTurn(ctx, o, w, proc, prompt, result.confirmed)
		proc.stop()
		if len(previous) > 0 {
			result.usage = append(previous, result.usage...)
		}
		if ctx.Err() == nil && len(w.repos) > 0 {
			report, cancel := context.WithTimeout(ctx, 4*time.Second)
			result.repos = w.reportRepos(report)
			cancel()
		}
		if result.err != nil || ctx.Err() != nil {
			return result
		}
		for empty := 0; len(x.queue) == 0; empty++ {
			err = result.report(l, nil)
			if !hasReason(err, "RUN_INPUT_PENDING") {
				result.reported = true
				result.err = err
				if err == nil {
					if e := d.store.confirmPreparation(w.pending); e != nil {
						d.log.Warn("workspace preparation not confirmed", "error", e)
					}
				}
				return result
			}
			if empty >= 3 {
				result.err = err
				result.reason = "toolProcess"
				result.detail = "The application reported pending input but did not deliver it."
				return result
			}
			if err = x.collect(ctx); err != nil {
				result.err = err
				return result
			}
			if ctx.Err() != nil {
				result.err = context.Cause(ctx)
				return result
			}
		}
		prompt.Turn = ""
		prompt.ResumeSessionID = result.session
		prompt.Session = "resume"
		if result.session == "" {
			prompt.Session = "fresh"
			prompt.RecoveryContext = ""
		}
	}
}
