package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

type jobOffer struct {
	Job struct {
		ID       string    `json:"id"`
		Kind     string    `json:"kind"`
		Spec     buildSpec `json:"spec"`
		Attempt  int       `json:"attempt"`
		FirstSeq int       `json:"firstSeq"`
		Lease    time.Time `json:"leaseExpiresAt"`
		Requires []string  `json:"requires"`
	} `json:"job"`
	App App `json:"app"`
}

func (o jobOffer) route() string { return "/jobs/" + url.PathEscape(o.Job.ID) + "/" }

type buildSpec struct {
	Repo    repository `json:"repo"`
	WorkDir string     `json:"workdir"`
	Command struct {
		Argv  []string `json:"argv"`
		Shell string   `json:"shell"`
	} `json:"command"`
	Env []struct {
		Name   string `json:"name"`
		Value  string `json:"value"`
		Secret bool   `json:"secret"`
	} `json:"env"`
	Outputs    []buildOutput `json:"outputs"`
	TimeoutSec int           `json:"timeoutSec"`
}

type buildOutput struct {
	Path     string `json:"path"`
	MaxBytes int64  `json:"maxBytes"`
	Upload   struct {
		URL         string            `json:"url"`
		Method      string            `json:"method"`
		ContentType string            `json:"contentType"`
		Headers     map[string]string `json:"headers"`
	} `json:"upload"`
}

type jobResult struct {
	Reason   string
	Detail   string
	SHA      string
	ExitCode *int
	Value    fields
}

type jobEvent struct {
	Type      string `json:"type"`
	Stream    string `json:"stream,omitempty"`
	Phase     string `json:"phase,omitempty"`
	Content   string `json:"content,omitempty"`
	Seq       int    `json:"seq"`
	At        string `json:"at"`
	Truncated bool   `json:"truncated,omitempty"`
}

func (d *daemon) executeJob(ctx context.Context, source *link, o jobOffer) {
	l, err := d.beginAttempt(source, o.Job.ID, true, o.Job.Attempt, o.Job.FirstSeq)
	if err != nil {
		d.log.Warn("could not record job claim", "error", err)
		return
	}
	defer func() { l.close(d, err) }()
	result := d.runJob(ctx, l, o)
	cause := context.Cause(ctx)
	if errors.Is(cause, errReleased) || result.Reason == "leaseLost" {
		return
	}
	operation, body := "complete", fields{"result": result.Value}
	switch {
	case errors.Is(cause, errServerCancel) || result.Reason == "cancelled":
		operation, body = "cancelAck", fields{}
	case cause != nil:
		operation, body = "fail", fields{"reason": "runnerOffline"}
	case result.Reason != "":
		operation, body = "fail", fields{"reason": result.Reason, "detail": result.Detail}
		if result.SHA != "" {
			body["sha"] = result.SHA
		}
		if result.ExitCode != nil {
			body["exitCode"] = *result.ExitCode
		}
	}
	report, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	err = retry(report, func(c context.Context) error { return l.post(c, operation, body, nil) })
}

func lostWork(err error) bool {
	return hasReason(err, "LEASE_LOST", "RUN_NOT_ACTIVE", "RUN_NOT_OWNED", "RUNNER_REVOKED", "RUNNER_KEY_INVALID", "RUNNER_OWNER_DISABLED")
}

func (d *daemon) runJob(ctx context.Context, l *workAttempt, o jobOffer) jobResult {
	if o.Job.Kind != "build" || !d.settings.AllowBuildJobs || o.Job.FirstSeq < 1 || !o.Job.Lease.After(time.Now()) {
		return jobResult{Reason: "jobUnsupported", Detail: "The runner cannot execute the offered job."}
	}
	policy, err := d.store.policy(l.Key)
	if err != nil || !policy.buildAllowed() {
		return jobResult{Reason: "policyRefused", Detail: "Build jobs are outside local policy."}
	}
	for _, f := range o.Job.Requires {
		if !slices.Contains(d.settings.advertisedFeatures(), f) {
			return jobResult{Reason: "policyRefused", Detail: "A job capability is unavailable."}
		}
	}
	s := o.Job.Spec
	if s.TimeoutSec < 1 || s.TimeoutSec > 6*60*60 || len(s.Env) > 200 || len(s.Outputs) > 20 || len(s.Command.Argv) > 200 || (s.Command.Shell == "") == (len(s.Command.Argv) == 0) {
		return jobResult{Reason: "jobUnsupported", Detail: "Invalid build job specification."}
	}
	work := l.private
	if err = os.Mkdir(work, 0700); err != nil {
		return jobResult{Reason: "setupFailed", Detail: "Could not create an isolated build directory."}
	}
	defer os.RemoveAll(work)
	dir := filepath.Join(work, "checkout")
	if err := os.Mkdir(dir, 0700); err != nil {
		return jobResult{Reason: "setupFailed", Detail: "Could not create the checkout directory."}
	}
	var state runState
	start, cancel := context.WithDeadline(ctx, o.Job.Lease)
	err = retry(start, func(c context.Context) error { return l.post(c, "start", fields{"workDir": dir}, &state) })
	cancel()
	if lostWork(err) {
		return jobResult{Reason: "leaseLost"}
	}
	if err != nil {
		return jobResult{Reason: "runnerOffline", Detail: "Could not start the build job."}
	}
	if state.Cancel {
		return jobResult{Reason: "cancelled"}
	}
	if state.Status != "running" || !state.Lease.After(time.Now()) {
		return jobResult{Reason: "leaseLost"}
	}
	buildCtx, stop := context.WithTimeout(ctx, time.Duration(s.TimeoutSec)*time.Second)
	logs := make(chan jobEvent, 32)
	workDone := make(chan jobResult, 1)
	go func() { workDone <- d.build(buildCtx, l, policy, s, dir, work, logs); close(logs) }()
	defer func() {
		stop()
		if workDone != nil {
			<-workDone
		}
	}()
	seq := o.Job.FirstSeq
	lease := state.Lease
	batch := make([]jobEvent, 0, 32)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		request, cancel := context.WithDeadline(ctx, lease)
		defer cancel()
		response, err := l.deliver(request, batch, nil, seq)
		if err != nil {
			return err
		}
		if response.Accepted+response.Duplicates != len(batch) {
			return errors.New("incomplete build event acknowledgment")
		}
		batch = batch[:0]
		if response.Cancel {
			return errServerCancel
		}
		return nil
	}
	reportFailure := func(err error) jobResult {
		if lostWork(err) {
			return jobResult{Reason: "leaseLost"}
		}
		if errors.Is(err, errServerCancel) {
			return jobResult{Reason: "cancelled"}
		}
		return jobResult{Reason: "runnerOffline", Detail: "Could not deliver build events."}
	}
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	renew := time.NewTicker(durationMS(l.LeaseMS, 15*time.Second, time.Second, 30*time.Second))
	defer renew.Stop()
	for {
		if !lease.After(time.Now()) {
			return jobResult{Reason: "leaseExpired"}
		}
		select {
		case <-ctx.Done():
			return jobResult{Reason: "runnerOffline"}
		case <-buildCtx.Done():
			return jobResult{Reason: "jobTimeout", Detail: "Build job exceeded its timeout."}
		case ev, ok := <-logs:
			if !ok {
				result := <-workDone
				workDone = nil
				if err := flush(); err != nil {
					return reportFailure(err)
				}
				return result
			}
			ev.Seq, ev.At = seq, stamp()
			seq++
			batch = append(batch, ev)
			if len(batch) >= 32 {
				if err := flush(); err != nil {
					return reportFailure(err)
				}
			}
		case <-tick.C:
			if err := flush(); err != nil {
				return reportFailure(err)
			}
		case <-renew.C:
			var update runState
			request, cancel := context.WithDeadline(ctx, lease)
			err := shortCall(request, func(c context.Context) error { return l.post(c, "lease", fields{}, &update) })
			cancel()
			if err != nil && !transient(err) {
				return reportFailure(err)
			}
			if update.Cancel {
				return jobResult{Reason: "cancelled"}
			}
			if !update.Lease.IsZero() {
				lease = update.Lease
			}
		}
	}
}

func (d *daemon) build(ctx context.Context, l *workAttempt, policy policyRule, s buildSpec, dir, temp string, logs chan<- jobEvent) jobResult {
	emit := func(e jobEvent) {
		select {
		case logs <- e:
		case <-ctx.Done():
		}
	}
	started := time.Now()
	emit(jobEvent{Type: "phase", Phase: "checkout"})
	git, err := localGit(d.settings)
	if err != nil {
		return jobResult{Reason: "checkoutFailed", Detail: "Git is required for build jobs."}
	}
	sha, err := git.jobCheckout(ctx, dir, s.Repo, policy)
	if errors.Is(err, errPolicyRefused) {
		return jobResult{Reason: "policyRefused", Detail: "The build repository is outside local policy."}
	}
	if err != nil {
		return jobResult{Reason: "checkoutFailed", Detail: "Could not check out the build revision."}
	}
	fail := func(reason, detail string) jobResult { return jobResult{Reason: reason, Detail: detail, SHA: sha} }
	work, err := containedDir(dir, s.WorkDir)
	if err != nil {
		return fail("commandFailed", "The requested build directory is unavailable.")
	}
	home := filepath.Join(temp, "home")
	if err = os.Mkdir(home, 0700); err != nil {
		return fail("setupFailed", "Could not create the build home.")
	}
	env := []string{"PATH=" + trustedPath(), "HOME=" + home, "TMPDIR=" + temp, "LANG=C.UTF-8"}
	secrets := []string{l.RunnerKey}
	if s.Repo.Auth != nil {
		secrets = append(secrets, s.Repo.Auth.Token)
	}
	if s.Repo.SSH != nil {
		secrets = append(secrets, s.Repo.SSH.PrivateKey)
	}
	for _, v := range s.Env {
		if !envPattern.MatchString(v.Name) || reservedEnv(v.Name) || strings.HasPrefix(strings.ToUpper(v.Name), "GIT_") || strings.ContainsRune(v.Value, 0) || len(v.Value) > 100000 {
			return fail("commandFailed", "Invalid build environment variable.")
		}
		env = append(env, v.Name+"="+v.Value)
		if v.Secret {
			secrets = append(secrets, v.Value)
		}
	}
	for _, output := range s.Outputs {
		for _, v := range output.Upload.Headers {
			secrets = append(secrets, v)
		}
	}
	redact := redactor(secrets)
	emit(jobEvent{Type: "phase", Phase: "command"})
	argv := s.Command.Argv
	if s.Command.Shell != "" {
		argv = []string{"/bin/sh", "-c", s.Command.Shell}
	}
	// Resolve named programs on the build's restricted PATH and relative paths inside its checkout.
	path, err := buildCommand(argv[0], work)
	if err != nil {
		return fail("commandFailed", "Build command executable is unavailable.")
	}
	cmd := exec.CommandContext(ctx, path, argv[1:]...)
	cmd.Dir, cmd.Env = work, env
	if os.PathSeparator == '/' {
		cmd.ExtraFiles = []*os.File{l.guard}
	}
	configureProcess(cmd)
	cmd.WaitDelay = 2 * time.Second
	stdout, stderr := &buildLog{emit: emit, stream: "stdout", redact: redact}, &buildLog{emit: emit, stream: "stderr", redact: redact}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err = cmd.Start()
	if err == nil {
		err = cmd.Wait()
		if cmd.Cancel != nil {
			_ = cmd.Cancel()
		}
	}
	stdout.flush()
	stderr.flush()
	if ctx.Err() != nil {
		return fail("jobTimeout", "Build command exceeded its timeout.")
	}
	if err != nil {
		result := fail("commandFailed", "Build command failed.")
		if cmd.ProcessState != nil {
			code := cmd.ProcessState.ExitCode()
			result.ExitCode = &code
		}
		return result
	}
	outputs := make([]fields, 0, len(s.Outputs))
	if len(s.Outputs) > 0 {
		emit(jobEvent{Type: "phase", Phase: "upload"})
	}
	for _, out := range s.Outputs {
		result, reason := uploadBuild(ctx, l.api, work, out, redact)
		if reason != "" {
			return fail(reason, "Could not publish a build output.")
		}
		outputs = append(outputs, result)
	}
	return jobResult{Value: fields{"kind": "build", "sha": sha, "exitCode": 0, "durationMs": time.Since(started).Milliseconds(), "outputs": outputs}}
}

func buildCommand(program, work string) (string, error) {
	if !strings.ContainsRune(program, os.PathSeparator) {
		for _, dir := range filepath.SplitList(trustedPath()) {
			p := filepath.Join(dir, program)
			if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() && (os.PathSeparator == '\\' || info.Mode().Perm()&0111 != 0) {
				return p, nil
			}
		}
		return "", errors.New("executable unavailable")
	}
	if filepath.IsAbs(program) {
		return program, nil
	}
	path, err := filepath.EvalSymlinks(filepath.Join(work, program))
	if err != nil || !within(work, path) {
		return "", errors.New("invalid executable path")
	}
	return path, nil
}

func validRelative(name string) bool {
	return len(name) <= 1024 && fs.ValidPath(name) && name != "." && !strings.ContainsAny(name, `\:`)
}

func containedDir(base, rel string) (string, error) {
	if rel == "" || rel == "." {
		return filepath.EvalSymlinks(base)
	}
	if !validRelative(rel) {
		return "", errors.New("invalid relative directory")
	}
	base, err := filepath.EvalSymlinks(base)
	if err != nil {
		return "", err
	}
	dir, err := filepath.EvalSymlinks(filepath.Join(base, filepath.FromSlash(rel)))
	if err != nil || !within(base, dir) {
		return "", errors.New("working directory escapes checkout")
	}
	return dir, nil
}

func uploadBuild(ctx context.Context, api apiClient, work string, out buildOutput, redact *strings.Replacer) (fields, string) {
	if !validRelative(out.Path) {
		return nil, "outputMissing"
	}
	root, err := os.OpenRoot(work)
	if err != nil {
		return nil, "outputMissing"
	}
	defer root.Close()
	info, err := root.Stat(filepath.FromSlash(out.Path))
	if err != nil || !info.Mode().IsRegular() || out.MaxBytes > 0 && info.Size() > out.MaxBytes {
		return nil, "outputMissing"
	}
	file, err := root.Open(filepath.FromSlash(out.Path))
	if err != nil {
		return nil, "outputMissing"
	}
	defer file.Close()
	if out.Upload.Method != http.MethodPost && out.Upload.Method != http.MethodPut {
		return nil, "uploadFailed"
	}
	target, err := url.Parse(out.Upload.URL)
	if err != nil || target.User != nil || target.Fragment != "" || target.Scheme == "" && target.Host != "" {
		return nil, "uploadFailed"
	}
	if !target.IsAbs() {
		target = api.server.ResolveReference(target)
	}
	plain := *target
	plain.RawQuery = ""
	plain.ForceQuery = false
	if _, err = parseServer(plain.String()); err != nil {
		return nil, "uploadFailed"
	}
	digest := sha256.New()
	request, err := http.NewRequestWithContext(ctx, out.Upload.Method, target.String(), io.TeeReader(io.LimitReader(file, info.Size()), digest))
	if err != nil {
		return nil, "uploadFailed"
	}
	request.ContentLength = info.Size()
	if info.Size() == 0 {
		request.Body = http.NoBody
	}
	for name, value := range out.Upload.Headers {
		request.Header.Set(name, value)
	}
	if request.Header.Get("Content-Type") == "" {
		contentType := out.Upload.ContentType
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		request.Header.Set("Content-Type", contentType)
	}
	response, err := api.http.Do(request)
	if err != nil {
		return nil, "uploadFailed"
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, "uploadFailed"
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, 10000))
	if err != nil {
		return nil, "uploadFailed"
	}
	text := redact.Replace(string(raw))
	var body any
	if json.Unmarshal([]byte(text), &body) != nil {
		body = text
	}
	return fields{"path": out.Path, "sha256": fmt.Sprintf("%x", digest.Sum(nil)), "size": info.Size(), "upload": fields{"status": response.StatusCode, "body": body}}, ""
}

type buildLog struct {
	mu        sync.Mutex
	emit      func(jobEvent)
	redact    *strings.Replacer
	stream    string
	line      []byte
	truncated bool
}

func (log *buildLog) Write(b []byte) (int, error) {
	log.mu.Lock()
	defer log.mu.Unlock()
	n := len(b)
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		end := len(b)
		if i >= 0 {
			end = i
		}
		count := min(end, (128<<10)-len(log.line))
		log.line = append(log.line, b[:count]...)
		log.truncated = log.truncated || count != end
		b = b[end:]
		if i >= 0 {
			log.flush()
			b = b[1:]
		}
	}
	return n, nil
}

func (log *buildLog) flush() {
	if len(log.line) == 0 && !log.truncated {
		return
	}
	text, cut := truncate(log.redact.Replace(strings.TrimSuffix(string(log.line), "\r")), maxEventText)
	log.emit(jobEvent{Type: "log", Stream: log.stream, Content: text, Truncated: cut || log.truncated})
	log.line = log.line[:0]
	log.truncated = false
}
