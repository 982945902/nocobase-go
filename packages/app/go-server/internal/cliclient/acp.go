package cliclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const bridgeProtocol = 4
const bridgeRoute = "/api/agentSessions/bridge/"

type bridgeDisk struct {
	ComputerID string `json:"computerId"`
	Key        string `json:"key"`
}
type acpBridge struct {
	c        *client
	ctx      context.Context
	cancel   context.CancelFunc
	session  *session
	roots    []string
	data     bridgeDisk
	started  string
	sessions map[string]*bridgeSession
	warm     *bridgeSession
	stopped  chan *failure
	wg       sync.WaitGroup
}
type bridgeSession struct {
	bridge          *acpBridge
	ctx             context.Context
	cancel          context.CancelFunc
	id              string
	pending         []map[string]any
	ready           chan struct{}
	events          chan map[string]any
	reporting       atomic.Bool
	warmTimer       *time.Timer
	warmAgent       string
	warmDirectory   string
	warmPrepared    bool
	mu              sync.Mutex
	phase           string
	batch           int
	state           map[string]any
	proc            *acpProcess
	acpID           string
	turn            *bridgeTurn
	withdrawn, seen map[string]bool
	permissionMu    sync.Mutex
	permissions     map[string]acpPermission
	discovering     atomic.Bool
	replaying       atomic.Bool
}

type bridgeTurn struct {
	promptID  string
	seq       any
	claiming  bool
	cancelled bool
	sent      chan bool
	notified  chan struct{}
}

func (c *client) acpCommand(id string, args []string) int {
	values := "name root"
	if id == "acp:service:install" {
		values += " pass-env"
	}
	flags, words, f := parseLocal(args, values, "service")
	if f == nil && len(words) > 0 {
		f = usage("Unexpected argument %s.", words[0])
	}
	if f != nil {
		return c.showError(commandName(id), f)
	}
	if strings.HasPrefix(id, "acp:service:") {
		return c.acpService(id, flags)
	}
	if id != "acp:start" {
		return c.showError(commandName(id), usage("Unknown ACP command."))
	}
	s, invalid := c.acpProfile()
	if invalid != nil {
		return c.showError(commandName(id), invalid)
	}
	roots, err := c.acpRoots(flags["root"])
	if err != nil {
		return c.showError(commandName(id), usage("%s", err))
	}
	name := flags.get("name")
	if name == "" {
		name, _ = os.Hostname()
		if name == "" {
			name = c.Bin
		}
	}
	file := c.bridgeStateFile(s)
	unlock, err := takeLocalLock(file + ".lock")
	if err != nil {
		return c.showError(commandName(id), fail("ACP_BRIDGE_LOCKED", err.Error(), exitGeneral))
	}
	defer unlock()
	ctx, cancel := context.WithCancel(c.ctx)
	defer cancel()
	b := &acpBridge{c: c, ctx: ctx, cancel: cancel, session: s, roots: roots, started: bridgeNow(), sessions: map[string]*bridgeSession{}, stopped: make(chan *failure, 1)}
	f = b.run(file, name, flags.get("service") != "")
	b.dropWarm()
	cancel()
	b.wg.Wait()
	if f == nil {
		return c.localResult(id, map[string]any{"disconnected": true}, "Disconnected.")
	}
	if f.Code == "AGENT_SESSIONS_UPGRADE_REQUIRED" {
		if protocol, ok := valueAt(f.Details, "metadata.protocol").(json.Number); !ok || bridgeUpgradeNeeded(protocol) {
			result, _, updateFailure := c.updateCLI(s, false)
			if updateFailure != nil {
				f.Message += " " + updateFailure.Message
			} else if result["updated"] == true {
				f.Message = fmt.Sprintf("Updated %s to %s. Restart the bridge.", c.Bin, result["latest"])
				return c.showError(commandName(id), f)
			}
		}
		if flags.get("service") != "" {
			bridgeSleep(c.ctx, 5*time.Minute)
		}
		return c.showError(commandName(id), f)
	}
	if flags.get("service") != "" && terminalBridgeFailure(f) {
		fmt.Fprintln(c.Err, bridgeNow(), f.Message)
		return 0
	}
	return c.showError(commandName(id), f)
}

func (c *client) acpProfile() (*session, *failure) {
	s, f := c.currentSession()
	if f != nil {
		return nil, f
	}
	if s == nil || s.profile == "" || s.kind == "run" || s.agentSession != "" {
		return nil, fail("INVALID_USAGE", fmt.Sprintf("Agent sessions require a signed-in profile. Run `%s login` first.", c.Bin), exitAuth)
	}
	return s, nil
}

func (c *client) acpRoots(items []string) ([]string, error) {
	if len(items) == 0 {
		items = []string{c.userHome()}
	}
	if len(items) > 20 {
		return nil, errors.New("at most 20 roots can be supplied")
	}
	roots := make([]string, 0, len(items))
	for _, item := range items {
		root, err := filepath.EvalSymlinks(c.expandedPath(item))
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(root)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("%s is not a directory", root)
		}
		if !slices.Contains(roots, root) {
			roots = append(roots, root)
		}
	}
	return roots, nil
}

func bridgeNow() string { return time.Now().UTC().Format(time.RFC3339Nano) }
func terminalBridgeFailure(f *failure) bool {
	return f != nil && (f.httpStatus == 401 || f.httpStatus == 403 || f.httpStatus == 404 || f.Code == "AGENT_SESSIONS_COMPUTER_NOT_FOUND" || f.Code == "AGENT_SESSIONS_BRIDGE_REPLACED" || f.Code == "AGENT_SESSIONS_UPGRADE_REQUIRED")
}

func (b *acpBridge) post(route string, headers http.Header, body map[string]any) (map[string]any, *failure) {
	c := *b.c
	c.ctx = b.ctx
	target, f := requestURL(b.session.server, serverPath(b.session.server, bridgeRoute+route), false)
	if f != nil {
		return nil, f
	}
	headers.Set("Accept", "application/json")
	headers.Set("Content-Type", "application/json")
	res, finish, f := c.send(http.MethodPost, target, headers, jsonReader(body), -1, requestTimeout, true, nil)
	if f != nil {
		return nil, f
	}
	defer finish()
	result, f := c.readResponse(res, true)
	if f != nil {
		return nil, f
	}
	if data := valueAt(result, "data"); data != nil {
		result = data
	}
	return acpObject(result), nil
}

func (b *acpBridge) computer(route string, body map[string]any) (map[string]any, *failure) {
	body["computerId"] = b.data.ComputerID
	headers := http.Header{}
	headers.Set("X-Nocobase-Computer-Key", b.data.Key)
	result, f := b.post(route, headers, body)
	if terminalBridgeFailure(f) {
		select {
		case b.stopped <- f:
			b.cancel()
		default:
		}
	}
	return result, f
}

func (b *acpBridge) run(file, name string, service bool) *failure {
	var disk bridgeDisk
	if raw, err := os.ReadFile(file); err == nil {
		_ = json.Unmarshal(raw, &disk)
	}
	agents := make([]map[string]any, len(acpAgents))
	var discovery sync.WaitGroup
	for i, agent := range acpAgents {
		info := map[string]any{"id": agent.id, "name": agent.name, "version": nil}
		agents[i] = info
		if len(agent.modes) > 0 {
			info["modes"] = agent.modes
		}
		if b.c.findACPProgram(agent) == "" {
			info["problem"] = "notInstalled"
			continue
		}
		discovery.Add(1)
		go func() {
			defer discovery.Done()
			p, err := b.c.startACPProcess(b.ctx, agent, os.TempDir(), nil, nil)
			if err != nil {
				info["problem"] = "failed"
				info["detail"] = acpText(err.Error(), 2000)
				return
			}
			defer p.stop()
			if v := acpText(valueAt(p.initialized, "agentInfo.version"), 100); v != "" {
				info["version"] = v
			}
		}()
	}
	discovery.Wait()
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	platform := runtime.GOOS
	if platform == "windows" {
		platform = "win32"
	}
	info := map[string]any{"name": name, "platform": platform, "arch": arch, "host": b.c.Bin + " " + b.c.Version, "roots": b.roots, "agents": agents}
	if home := b.c.userHome(); home != "" {
		info["home"] = home
	}
	registration := map[string]any{"protocol": bridgeProtocol, "bridgeStartedAt": b.started, "computerId": optionalString(disk.ComputerID), "computer": info}
	register := func(useKey bool) *failure {
		headers := b.session.headers()
		if useKey {
			headers = http.Header{}
			headers.Set("X-Nocobase-Computer-Key", disk.Key)
		}
		result, f := b.post("register", headers, registration)
		if f != nil {
			return f
		}
		next := bridgeDisk{ComputerID: textOf(result["computerId"]), Key: textOf(result["key"])}
		if next.Key == "" && useKey {
			next.Key = disk.Key
		}
		if next.ComputerID == "" || next.Key == "" {
			return fail("ACP_INVALID_RESPONSE", "The application returned incomplete computer registration.", exitGeneral)
		}
		if err := writeAtomic(file, next); err != nil {
			return fail("ACP_STATE_FAILED", err.Error(), exitGeneral)
		}
		b.data = next
		return nil
	}
	if f := register(disk.Key != "" && disk.ComputerID != ""); f != nil {
		if !service && (f.httpStatus == 401 || f.Code == "AGENT_SESSIONS_COMPUTER_NOT_FOUND") && disk.Key != "" {
			if f.Code == "AGENT_SESSIONS_COMPUTER_NOT_FOUND" {
				registration["computerId"] = nil
			}
			f = register(false)
		}
		if f != nil {
			if b.ctx.Err() != nil {
				return nil
			}
			return f
		}
	}
	if !b.c.flags.quiet && !b.c.flags.json {
		fmt.Fprintf(b.c.Out, "Connected to %s as %s.\n", b.session.server, name)
	}
	delay := time.Second
	for b.ctx.Err() == nil {
		result, f := b.computer("poll", map[string]any{"protocol": bridgeProtocol, "bridgeStartedAt": b.started, "wait": true})
		if f != nil {
			if terminalBridgeFailure(f) {
				return f
			}
			if !bridgeSleep(b.ctx, delay) {
				break
			}
			delay = min(delay*2, 30*time.Second)
			continue
		}
		delay = time.Second
		commands := acpArray(result["commands"])
		for _, item := range commands {
			b.dispatch(acpObject(item))
		}
		if len(commands) == 0 && !bridgeSleep(b.ctx, 200*time.Millisecond) {
			break
		}
	}
	select {
	case f := <-b.stopped:
		return f
	default:
		return nil
	}
}

func bridgeSleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
func optionalString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (b *acpBridge) authorizeDir(requested string) (string, error) {
	if requested == "~" || strings.HasPrefix(requested, "~/") {
		requested = b.c.expandedPath(requested)
	}
	if !filepath.IsAbs(requested) {
		return "", errors.New("Choose an absolute directory on this computer.")
	}
	resolved, err := filepath.EvalSymlinks(requested)
	if err != nil {
		return "", err
	}
	for _, root := range b.roots {
		if rel, err := filepath.Rel(root, resolved); err == nil && filepath.IsLocal(rel) {
			info, err := os.Stat(resolved)
			if err != nil {
				return "", err
			}
			if info.IsDir() {
				return resolved, nil
			}
		}
	}
	return "", errors.New("The directory is outside the folders shared with the application.")
}

func (b *acpBridge) promptIdentity(id, prompt string, seq any) map[string]any {
	return map[string]any{"sessionId": id, "promptId": prompt, "seq": seq, "protocol": bridgeProtocol, "bridgeStartedAt": b.started}
}
func (b *acpBridge) task(run func()) { b.wg.Add(1); go func() { defer b.wg.Done(); run() }() }

func (b *acpBridge) newSession(id string) *bridgeSession {
	ctx, cancel := context.WithCancel(b.ctx)
	return &bridgeSession{bridge: b, ctx: ctx, cancel: cancel, id: id, ready: make(chan struct{}, 1), events: make(chan map[string]any, 256), withdrawn: map[string]bool{}, seen: map[string]bool{}, permissions: map[string]acpPermission{}}
}

func (b *acpBridge) dropWarm() {
	if b.warm != nil {
		b.warm.warmTimer.Stop()
		b.warm.cancel()
		b.warm = nil
	}
}

func (b *acpBridge) dispatch(cmd map[string]any) {
	kind := textOf(cmd["type"])
	target := acpObject(cmd["session"])
	id := textOf(target["id"])
	switch kind {
	case "listFolders":
		if validBridgeID(textOf(cmd["requestId"])) && validBridgeText(textOf(cmd["path"]), 1000) {
			b.task(func() { b.reply(cmd, nil) })
		}
		return
	case "discoverChoices":
		id = textOf(cmd["sessionId"])
		if value, present := cmd["sessionId"]; present && !validBridgeID(textOf(value)) {
			return
		}
		if !validBridgeID(textOf(cmd["requestId"])) || !validBridgeDestination(cmd) {
			return
		}
		if id == "" || b.sessions[id] != nil {
			b.task(func() { b.reply(cmd, nil) })
			return
		}
		b.dropWarm()
		s := b.newSession(id)
		s.warmAgent, s.warmDirectory = textOf(cmd["agentId"]), textOf(cmd["cwd"])
		s.discovering.Store(true)
		s.enqueue(cmd)
		s.warmTimer = time.AfterFunc(5*time.Minute, s.cancel)
		b.warm = s
		b.task(s.work)
		return
	case "close":
		id = textOf(cmd["sessionId"])
		if !validBridgeID(id) {
			return
		}
		if b.warm != nil && b.warm.id == id {
			b.dropWarm()
		}
		if s := b.sessions[id]; s != nil {
			s.cancel()
			delete(b.sessions, id)
		}
		return
	case "withdrawPrompt":
		id = textOf(cmd["sessionId"])
		prompt := textOf(cmd["promptId"])
		if !validBridgeID(id) || !validBridgeID(prompt) || !validBridgeSeq(cmd["seq"]) {
			return
		}
		if s := b.sessions[id]; s != nil {
			s.mu.Lock()
			withdraw := s.turn == nil || s.turn.promptID != prompt || s.turn.claiming
			if withdraw {
				s.withdrawn[prompt] = true
				s.pending = slices.DeleteFunc(s.pending, func(queued map[string]any) bool {
					return queued["type"] == "prompt" && queued["promptId"] == prompt
				})
			}
			s.mu.Unlock()
			if !withdraw {
				return
			}
		}
		b.task(func() { b.computer("withdrawn", b.promptIdentity(id, prompt, cmd["seq"])) })
		return
	}
	previous, hasPrevious := target["acpSessionId"]
	if !validBridgeID(id) || !validBridgeDestination(target) || !hasPrevious || previous != nil && !validBridgeID(textOf(previous)) {
		return
	}
	s := b.sessions[id]
	if s != nil && s.ctx.Err() != nil {
		delete(b.sessions, id)
		s = nil
	}
	switch kind {
	case "cancel":
		if s != nil {
			s.abortTurn()
		}
		return
	case "permission":
		requestID, optionID := textOf(cmd["requestId"]), textOf(cmd["optionId"])
		value, present := cmd["optionId"]
		if s != nil && present && validBridgeID(requestID) && (value == nil || validBridgeID(optionID)) {
			s.answerPermission(requestID, optionID)
		}
		return
	case "choose":
		if !validBridgeID(textOf(cmd["choiceId"])) || !validBridgeID(textOf(cmd["value"])) {
			return
		}
	case "prompt":
		if !validBridgePrompt(cmd) {
			return
		}
	default:
		return
	}
	if s == nil {
		if warm := b.warm; warm != nil && warm.id == id {
			if warm.warmAgent == textOf(target["agentId"]) && warm.warmDirectory == textOf(target["cwd"]) && textOf(target["acpSessionId"]) == "" && warm.ctx.Err() == nil && warm.warmTimer.Stop() {
				s = warm
				b.warm = nil
			} else {
				b.dropWarm()
			}
		}
		if s == nil {
			s = b.newSession(id)
			b.task(s.work)
		}
		b.sessions[id] = s
		s.reporting.Store(true)
		b.task(s.report)
	}
	s.enqueue(cmd)
}

func (s *bridgeSession) enqueue(cmd map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cmd["type"] == "prompt" {
		id := textOf(cmd["promptId"])
		if s.withdrawn[id] || s.seen[id] {
			return
		}
		s.seen[id] = true
	}
	if len(s.pending) == 0 {
		select {
		case s.ready <- struct{}{}:
		default:
		}
	}
	s.pending = append(s.pending, cmd)
}

func (s *bridgeSession) nextCommand() (map[string]any, *bridgeTurn) {
	for s.ctx.Err() == nil {
		s.mu.Lock()
		if len(s.pending) != 0 {
			cmd := s.pending[0]
			s.pending[0] = nil
			s.pending = s.pending[1:]
			if cmd["type"] == "prompt" {
				s.turn = &bridgeTurn{promptID: textOf(cmd["promptId"]), seq: cmd["seq"], claiming: true}
			}
			turn := s.turn
			s.mu.Unlock()
			return cmd, turn
		}
		s.mu.Unlock()
		select {
		case <-s.ctx.Done():
		case <-s.ready:
		}
	}
	return nil, nil
}

func validBridgeDestination(target map[string]any) bool {
	settings := acpObject(target["settings"])
	if !validBridgeText(textOf(target["agentId"]), 40) || !validBridgeText(textOf(target["cwd"]), 1000) || settings == nil {
		return false
	}
	for id, value := range settings {
		if !validBridgeID(id) || !validBridgeID(textOf(value)) {
			return false
		}
	}
	return true
}

func validBridgeID(id string) bool { return validBridgeText(id, 200) }
func validBridgeSeq(v any) bool {
	n, ok := v.(json.Number)
	if !ok {
		return false
	}
	seq, err := n.Float64()
	return err == nil && seq > 0 && seq <= 9007199254740991 && float64(int64(seq)) == seq
}
func bridgeUpgradeNeeded(protocol json.Number) bool {
	n, err := protocol.Int64()
	return err == nil && n > bridgeProtocol
}

func (b *acpBridge) reply(cmd map[string]any, warm *bridgeSession) {
	requestID := textOf(cmd["requestId"])
	if !validBridgeID(requestID) {
		return
	}
	response := map[string]any{"requestId": requestID, "listing": nil, "error": nil}
	kind := textOf(cmd["type"])
	if kind == "listFolders" {
		root, err := b.authorizeDir(textOf(cmd["path"]))
		if err == nil {
			var entries []os.DirEntry
			entries, err = os.ReadDir(root)
			if err == nil {
				folders := []string{}
				for _, e := range entries {
					if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
						folders = append(folders, e.Name())
					}
				}
				response["listing"] = map[string]any{"path": root, "folders": folders[:min(len(folders), 500)], "truncated": len(folders) > 500}
			}
		}
		if err != nil {
			response["error"] = acpText(err.Error(), 2000)
		}
	} else {
		var state map[string]any
		var err error
		if warm == nil {
			ctx, cancel := context.WithTimeout(b.ctx, 45*time.Second)
			defer cancel()
			s := &bridgeSession{bridge: b, ctx: ctx}
			var proc *acpProcess
			proc, state, err = s.open(cmd, false, nil)
			if proc != nil {
				defer proc.stop()
			}
		} else if err = warm.ensure(cmd); err == nil {
			warm.warmPrepared = true
			state = warm.choiceOptions()
		}
		if err != nil {
			response["error"] = acpText(err.Error(), 2000)
		} else {
			status := "available"
			if state["configOptions"] == nil && state["modes"] == nil {
				status = "unsupported"
			}
			response["discovery"] = map[string]any{"status": status, "choices": acpChoices(state)}
		}
	}
	b.computer("reply", response)
}

func (s *bridgeSession) emit(event map[string]any) {
	if !s.reporting.Load() {
		return
	}
	event["at"] = bridgeNow()
	select {
	case s.events <- event:
	case <-s.ctx.Done():
	}
}

func (s *bridgeSession) startup(phase string) {
	s.mu.Lock()
	s.phase = phase
	s.mu.Unlock()
	s.emit(nilEvent())
}
func nilEvent() map[string]any { return map[string]any{} }

func (s *bridgeSession) report() {
	for s.ctx.Err() == nil {
		select {
		case <-s.ctx.Done():
			return
		case e := <-s.events:
			events := make([]map[string]any, 0, 1)
			if e["kind"] != nil {
				events = append(events, e)
			}
		drain:
			for len(events) < 200 {
				select {
				case e = <-s.events:
					if e["kind"] != nil {
						events = append(events, e)
					}
				default:
					break drain
				}
			}
			s.mu.Lock()
			state, phase := s.reportState(), s.phase
			s.mu.Unlock()
			s.batch++
			payload := map[string]any{"sessionId": s.id, "batch": s.batch, "bridgeStartedAt": s.bridge.started, "events": events, "state": state, "startup": optionalString(phase)}
			for delay := time.Second; s.ctx.Err() == nil; delay = min(delay*2, 30*time.Second) {
				result, f := s.bridge.computer("report", payload)
				if f == nil {
					if result["open"] == false {
						s.cancel()
					}
					break
				}
				if f.httpStatus > 0 && f.httpStatus < 500 && f.httpStatus != 429 {
					break
				}
				if !bridgeSleep(s.ctx, delay) {
					break
				}
			}
		}
	}
}

func (s *bridgeSession) work() {
	defer func() {
		if s.proc != nil {
			s.proc.stop()
		}
	}()
	for {
		cmd, turn := s.nextCommand()
		if cmd == nil {
			return
		}
		if cmd["type"] == "discoverChoices" {
			s.bridge.reply(cmd, s)
			s.discovering.Store(false)
			continue
		}
		target := acpObject(cmd["session"])
		if cmd["type"] == "prompt" {
			s.prompt(cmd, target, turn)
			continue
		}
		if err := s.ensure(target); err != nil {
			s.emit(map[string]any{"kind": "notice", "level": "error", "message": acpText(err.Error(), 32768)})
			continue
		}
		ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
		s.choose(ctx, textOf(cmd["choiceId"]), textOf(cmd["value"]))
		cancel()
	}
}
