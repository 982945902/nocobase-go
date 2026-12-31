package cliclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"
)

func (s *bridgeSession) open(target map[string]any, live bool, handler func(*acpProcess, acpWire)) (*acpProcess, map[string]any, error) {
	c := s.bridge.c
	index := slices.IndexFunc(acpAgents, func(a acpAgent) bool { return a.id == target["agentId"] })
	if index < 0 {
		return nil, nil, errors.New("This computer does not support the selected agent.")
	}
	agent := acpAgents[index]
	root, err := s.bridge.authorizeDir(textOf(target["cwd"]))
	if err != nil {
		return nil, nil, err
	}
	var env []string
	if live {
		profile := s.bridge.session.profile
		signed, f := c.userSession(profile, true)
		if f != nil || signed == nil || signed.server.String() != s.bridge.session.server.String() {
			return nil, nil, errors.New("The bridge-selected profile is no longer available for this server. Sign in and restart the bridge.")
		}
		sources, err := c.skillSources(c.packageRoot())
		if err != nil || !slices.ContainsFunc(sources, func(source skillSource) bool { return source.name == studioSkill }) {
			return nil, nil, errors.New("This CLI does not ship the nb-studio-cli Skill required by agent sessions. Update the CLI.")
		}
		if slices.Contains(skillTools, agent.id) {
			if _, _, f := c.manageSkills(true, false, []string{agent.id}); f != nil && f.Code != "SKILLS_NEWER_REGISTRY" {
				return nil, nil, errors.New(f.Message)
			}
		}
		env = []string{c.EnvPrefix + "_PROFILE=" + profile, c.EnvPrefix + "_AGENT_SESSION=" + s.id}
	}
	proc, err := c.startACPProcess(s.ctx, agent, root, env, handler)
	if err != nil {
		return nil, nil, err
	}
	success := false
	defer func() {
		if !success {
			proc.stop()
		}
	}()
	if live {
		s.startup("opening")
	}
	ctx, cancel := context.WithTimeout(s.ctx, 60*time.Second)
	defer cancel()
	opened, err := s.openNativeSession(ctx, proc, root, textOf(target["acpSessionId"]), live)
	if err != nil {
		return nil, nil, err
	}
	if !validBridgeID(textOf(opened["sessionId"])) {
		return nil, nil, errors.New("The agent did not supply a valid ACP session ID.")
	}
	if live {
		s.startup("configuring")
	}
	settings := acpObject(target["settings"])
	wanted := map[string]string{}
	choices := acpChoices(opened)
	for _, entry := range choices {
		choice := acpObject(entry)
		if choice["category"] != "mode" {
			continue
		}
		for _, mode := range agent.modes {
			if choiceOffers(choice, mode) {
				wanted[textOf(choice["id"])] = mode
				break
			}
		}
		break
	}
	for key, value := range settings {
		wanted[key] = textOf(value)
	}
	if err := applyACPSettings(ctx, proc, opened, wanted); err != nil {
		return nil, nil, err
	}
	success = true
	return proc, opened, nil
}

func applyACPSettings(ctx context.Context, proc *acpProcess, opened map[string]any, wanted map[string]string) error {
	order := make([]string, 0, len(wanted))
	for key := range wanted {
		order = append(order, key)
	}
	slices.Sort(order)
	for _, entry := range acpChoices(opened) {
		choice := acpObject(entry)
		key := textOf(choice["id"])
		if i := slices.Index(order, key); choice["category"] == "model" && i > 0 {
			copy(order[1:i+1], order[:i])
			order[0] = key
			break
		}
	}
	for _, key := range order {
		if err := applyACPChoice(ctx, proc, opened, key, wanted[key]); err != nil {
			return err
		}
	}
	for key, val := range wanted {
		choice := findACPChoice(opened, key)
		if choice["currentValue"] != val {
			return fmt.Errorf("The agent did not apply setting %q to %q.", key, val)
		}
	}
	return nil
}

func (s *bridgeSession) ensure(target map[string]any) error {
	if s.proc != nil {
		select {
		case <-s.proc.done:
			s.mu.Lock()
			s.proc = nil
			s.mu.Unlock()
		default:
			if s.warmPrepared {
				settings := acpObject(target["settings"])
				wanted := make(map[string]string, len(settings))
				for key, value := range settings {
					wanted[key] = textOf(value)
				}
				options := s.choiceOptions()
				ctx, cancel := context.WithTimeout(s.ctx, 60*time.Second)
				defer cancel()
				if err := applyACPSettings(ctx, s.proc, options, wanted); err != nil {
					return err
				}
				s.warmPrepared = false
				s.saveChoiceOptions(options)
			}
			return nil
		}
	}
	if s.acpID != "" && textOf(target["acpSessionId"]) == "" {
		target["acpSessionId"] = s.acpID
	}
	s.startup("starting")
	proc, state, err := s.open(target, true, s.handle)
	if err != nil {
		s.startup("")
		return err
	}
	agent := acpObject(proc.initialized["agentInfo"])
	label := strings.TrimSpace(textOf(agent["title"]) + " " + textOf(agent["version"]))
	if textOf(agent["title"]) == "" {
		label = strings.TrimSpace(textOf(agent["name"]) + " " + textOf(agent["version"]))
	}
	s.mu.Lock()
	s.proc, s.acpID = proc, textOf(state["sessionId"])
	old := s.state
	s.state = map[string]any{"acpSessionId": s.acpID, "agent": acpText(label, 200), "choices": acpChoices(state), "commands": []any{}, "title": nil, "context": nil, "options": state}
	for _, key := range []string{"commands", "title", "context"} {
		if value, ok := old[key]; ok {
			s.state[key] = value
		}
	}
	s.mu.Unlock()
	s.startup("")
	return nil
}

func (s *bridgeSession) openNativeSession(ctx context.Context, proc *acpProcess, root, previous string, live bool) (map[string]any, error) {
	params := map[string]any{"cwd": root, "mcpServers": []any{}}
	if previous != "" {
		caps := acpObject(proc.initialized["agentCapabilities"])
		method := ""
		if acpObject(acpObject(caps["sessionCapabilities"])["resume"]) != nil {
			method = "session/resume"
		} else if caps["loadSession"] == true {
			method = "session/load"
		}
		if method != "" {
			params["sessionId"] = previous
			s.replaying.Store(method == "session/load")
			opened, err := proc.call(ctx, method, params)
			s.replaying.Store(false)
			if err == nil {
				if opened == nil {
					opened = map[string]any{}
				}
				opened["sessionId"] = previous
				return opened, nil
			}
			var rpc *acpRPCError
			if !errors.As(err, &rpc) || rpc.Code != -32002 {
				return nil, err
			}
			delete(params, "sessionId")
		}
		if live {
			s.emit(map[string]any{"kind": "notice", "level": "warning", "message": "The agent's earlier conversation could not be continued, so this message starts a new one."})
		}
	}
	return proc.call(ctx, "session/new", params)
}

func (s *bridgeSession) reportState() map[string]any {
	if textOf(s.state["acpSessionId"]) == "" {
		return nil
	}
	state := make(map[string]any, len(s.state)-1)
	for k, v := range s.state {
		if k != "options" {
			state[k] = v
		}
	}
	return state
}

func findACPChoice(state map[string]any, key string) map[string]any {
	for _, entry := range acpChoices(state) {
		if c := acpObject(entry); c["id"] == key {
			return c
		}
	}
	return nil
}
func choiceOffers(choice map[string]any, value string) bool {
	return slices.ContainsFunc(acpArray(choice["options"]), func(option any) bool { return acpObject(option)["value"] == value })
}

func applyACPChoice(ctx context.Context, proc *acpProcess, state map[string]any, id, value string) error {
	choice := findACPChoice(state, id)
	if !choiceOffers(choice, value) {
		return fmt.Errorf("The agent no longer supports setting %q to %q. Choose settings again before sending.", id, value)
	}
	if choice["currentValue"] == value {
		return nil
	}
	for _, entry := range acpArray(state["configOptions"]) {
		setting := acpObject(entry)
		if setting["id"] != id {
			continue
		}
		result, err := proc.call(ctx, "session/set_config_option", map[string]any{"sessionId": state["sessionId"], "configId": id, "value": value})
		if err != nil {
			return err
		}
		if options := result["configOptions"]; options != nil {
			state["configOptions"] = options
		} else {
			setting["currentValue"] = value
		}
		return nil
	}
	_, err := proc.call(ctx, "session/set_mode", map[string]any{"sessionId": state["sessionId"], "modeId": value})
	if err == nil {
		acpObject(state["modes"])["currentModeId"] = value
	}
	return err
}

func (s *bridgeSession) choiceOptions() map[string]any {
	s.mu.Lock()
	raw, _ := json.Marshal(s.state["options"])
	s.mu.Unlock()
	var options map[string]any
	_ = json.Unmarshal(raw, &options)
	return options
}

func (s *bridgeSession) choose(ctx context.Context, id, value string) {
	options := s.choiceOptions()
	if choice := findACPChoice(options, id); choice == nil || choice["currentValue"] == value {
		return
	}
	if err := applyACPChoice(ctx, s.proc, options, id, value); err != nil {
		s.emit(map[string]any{"kind": "notice", "level": "error", "message": acpText(err.Error(), 32768)})
		return
	}
	s.saveChoiceOptions(options)
}

func (s *bridgeSession) saveChoiceOptions(options map[string]any) {
	s.mu.Lock()
	s.state["options"] = options
	s.state["choices"] = acpChoices(options)
	s.mu.Unlock()
	s.emit(nilEvent())
}

var acpImageMIME = regexp.MustCompile(`^image/[a-z0-9.+-]+$`)

func validBridgeText(text string, limit int) bool {
	if len(text) <= limit {
		return text != ""
	}
	units := 0
	for _, r := range text {
		units += utf16.RuneLen(r)
		if units > limit {
			return false
		}
	}
	return true
}

func validBridgePrompt(cmd map[string]any) bool {
	content := acpArray(cmd["content"])
	seq, hasSeq := cmd["seq"]
	if !validBridgeID(textOf(cmd["promptId"])) || hasSeq && !validBridgeSeq(seq) || len(content) == 0 || len(content) > 20 {
		return false
	}
	for _, part := range content {
		item := acpObject(part)
		switch item["type"] {
		case "text":
			if !validBridgeText(textOf(item["text"]), 100_000) {
				return false
			}
		case "image":
			if !validBridgeText(textOf(item["data"]), 14_000_000) || !acpImageMIME.MatchString(textOf(item["mimeType"])) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func bridgeTurnEnded(promptID string, seq, stopReason any) map[string]any {
	event := map[string]any{"kind": "turnEnded", "promptId": promptID, "stopReason": stopReason, "usage": nil, "error": nil}
	if seq != nil {
		event["seq"] = seq
	}
	return event
}

func (s *bridgeSession) prompt(cmd, target map[string]any, turn *bridgeTurn) {
	defer func() {
		s.mu.Lock()
		s.turn = nil
		s.mu.Unlock()
	}()
	s.mu.Lock()
	skip := turn.cancelled || s.withdrawn[turn.promptID]
	s.mu.Unlock()
	if skip {
		return
	}
	var result map[string]any
	var f *failure
	if turn.seq == nil {
		s.emit(map[string]any{"kind": "notice", "level": "warning", "message": "A message queued before the bridge upgrade cannot start safely. Copy it into a new message to send it again; messages already received by an older bridge may still run there."})
	} else {
		result, f = s.bridge.computer("claim", s.bridge.promptIdentity(s.id, turn.promptID, turn.seq))
	}
	s.mu.Lock()
	if turn.cancelled || s.withdrawn[turn.promptID] || s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	turn.claiming = false
	s.mu.Unlock()
	if f != nil || result["execute"] != true {
		s.emit(bridgeTurnEnded(turn.promptID, turn.seq, "cancelled"))
		return
	}
	s.emit(map[string]any{"kind": "turnStarted", "promptId": turn.promptID})
	end := bridgeTurnEnded(turn.promptID, turn.seq, nil)
	defer func() {
		s.mu.Lock()
		notified := turn.notified
		s.turn = nil
		s.mu.Unlock()
		if notified != nil {
			<-notified
		}
		s.cancelPermissions()
		s.emit(end)
	}()
	if err := s.ensure(target); err != nil {
		end["error"] = acpText(err.Error(), 32768)
		return
	}
	content := acpArray(cmd["content"])
	if !slices.Contains(skillTools, textOf(target["agentId"])) {
		sources, err := s.bridge.c.skillSources(s.bridge.c.packageRoot())
		if err != nil {
			end["error"] = acpText(err.Error(), 32768)
			return
		}
		i := slices.IndexFunc(sources, func(source skillSource) bool { return source.name == studioSkill })
		if i < 0 {
			end["error"] = "The packaged nb-studio-cli Skill is unavailable."
			return
		}
		source := sources[i]
		file := filepath.Join(source.path, "SKILL.md")
		raw, err := os.ReadFile(file)
		if err != nil {
			end["error"] = acpText(err.Error(), 32768)
			return
		}
		instructions := "# Studio session instructions\n\nFollow the packaged nb-studio-cli Skill below. Resolve its relative references from " + source.path + ". Keep the bridge-selected profile and agent session environment.\n\n" + string(raw) + "\n\n# Current message"
		content = append([]any{map[string]any{"type": "text", "text": instructions}}, content...)
	}
	s.mu.Lock()
	if turn.cancelled {
		s.mu.Unlock()
		end["stopReason"] = "cancelled"
		return
	}
	sent := make(chan bool, 1)
	turn.sent = sent
	s.mu.Unlock()
	answer, err := s.proc.callWithSend(s.ctx, "session/prompt", map[string]any{"sessionId": s.acpID, "prompt": content}, sent)
	if err != nil {
		end["error"] = acpText(err.Error(), 32768)
		return
	}
	end["stopReason"] = optionalString(acpText(answer["stopReason"], 40))
	end["usage"] = answer["usage"]
}

func (s *bridgeSession) abortTurn() {
	s.mu.Lock()
	var dropped []map[string]any
	var sent <-chan bool
	var notified chan struct{}
	var proc *acpProcess
	var id string
	if turn := s.turn; turn != nil && !turn.cancelled {
		turn.cancelled = true
		if turn.claiming {
			dropped = append(dropped, bridgeTurnEnded(turn.promptID, turn.seq, "cancelled"))
		} else if turn.sent != nil {
			turn.notified = make(chan struct{})
			sent, notified, proc, id = turn.sent, turn.notified, s.proc, s.acpID
		}
	}
	s.pending = slices.DeleteFunc(s.pending, func(cmd map[string]any) bool {
		if cmd["type"] != "prompt" {
			return false
		}
		dropped = append(dropped, bridgeTurnEnded(textOf(cmd["promptId"]), cmd["seq"], "cancelled"))
		return true
	})
	s.mu.Unlock()
	for _, event := range dropped {
		s.emit(event)
	}
	s.cancelPermissions()
	if notified != nil {
		s.bridge.task(func() {
			defer close(notified)
			if <-sent {
				_ = proc.send(map[string]any{"method": "session/cancel", "params": map[string]any{"sessionId": id}})
			}
		})
	}
}

func (s *bridgeSession) handle(proc *acpProcess, msg acpWire) {
	switch msg.Method {
	case "session/update":
		if s.replaying.Load() {
			return
		}
		update := acpObject(msg.Params["update"])
		kind := textOf(update["sessionUpdate"])
		if kind == "" {
			return
		}
		change := true
		s.mu.Lock()
		if s.state == nil {
			s.state = map[string]any{}
		}
		switch kind {
		case "available_commands_update":
			commands := []any{}
			for _, entry := range acpArray(update["availableCommands"]) {
				item := acpObject(entry)
				if name := acpText(item["name"], 200); name != "" {
					commands = append(commands, map[string]any{"name": name, "description": acpText(item["description"], 2000)})
				}
				if len(commands) == 200 {
					break
				}
			}
			s.state["commands"] = commands
		case "session_info_update":
			s.state["title"] = optionalString(acpText(update["title"], 500))
		case "usage_update":
			s.state["context"] = map[string]any{"used": update["used"], "size": update["size"], "cost": update["cost"]}
			if update["cost"] == nil {
				delete(acpObject(s.state["context"]), "cost")
			}
		case "config_option_update", "current_mode_update":
			if options := acpObject(s.state["options"]); options != nil {
				if kind == "config_option_update" {
					options["configOptions"] = update["configOptions"]
				} else {
					if mode := acpObject(options["modes"]); mode != nil {
						mode["currentModeId"] = update["currentModeId"]
					}
					for _, value := range acpArray(options["configOptions"]) {
						if option := acpObject(value); option["category"] == "mode" {
							option["currentValue"] = update["currentModeId"]
						}
					}
				}
				s.state["choices"] = acpChoices(options)
			}
		default:
			change = false
		}
		s.mu.Unlock()
		if change {
			s.emit(nilEvent())
		} else {
			s.emit(map[string]any{"kind": "update", "update": capACP(update)})
		}
	case "session/request_permission":
		if msg.hasRequestID() {
			s.permission(proc, msg)
		}
	default:
		if msg.hasRequestID() {
			_ = proc.reply(msg.ID, nil, &acpRPCError{Code: -32601, Message: "Method not found"})
		}
	}
}

func capACP(value any) any {
	switch data := value.(type) {
	case string:
		return acpText(data, 32768)
	case map[string]any:
		for k, v := range data {
			data[k] = capACP(v)
		}
	case []any:
		for i, v := range data {
			data[i] = capACP(v)
		}
	}
	return value
}

const acpPermissionTimeout = 30 * time.Minute

type acpPermission struct {
	answer  chan string
	options []any
}

func replyACPPermission(proc *acpProcess, id json.RawMessage, option string) {
	outcome := map[string]any{"outcome": "cancelled"}
	if option != "" {
		outcome = map[string]any{"outcome": "selected", "optionId": option}
	}
	_ = proc.reply(id, map[string]any{"outcome": outcome}, nil)
}

func (s *bridgeSession) permission(proc *acpProcess, msg acpWire) {
	s.permissionMu.Lock()
	defer s.permissionMu.Unlock()
	s.mu.Lock()
	turnCancelled := s.turn != nil && s.turn.cancelled
	s.mu.Unlock()
	if !s.reporting.Load() || s.discovering.Load() || turnCancelled || s.ctx.Err() != nil {
		go replyACPPermission(proc, msg.ID, "")
		return
	}
	options := []any{}
	var allowAlways, allowOnce, rejectOnce string
	for _, entry := range acpArray(msg.Params["options"]) {
		item := acpObject(entry)
		id, name, kind := textOf(item["optionId"]), acpText(item["name"], 200), acpText(item["kind"], 40)
		if !validBridgeID(id) || name == "" || kind == "" {
			continue
		}
		switch kind {
		case "allow_always":
			if allowAlways == "" {
				allowAlways = id
			}
		case "allow_once":
			if allowOnce == "" {
				allowOnce = id
			}
		case "reject_once":
			if rejectOnce == "" {
				rejectOnce = id
			}
		}
		if len(options) < 10 {
			options = append(options, map[string]any{"optionId": id, "name": name, "kind": kind})
		}
	}
	if proc.allowAll {
		if allowAlways == "" {
			allowAlways = allowOnce
		}
		if allowAlways != "" {
			go replyACPPermission(proc, msg.ID, allowAlways)
			return
		}
	}
	requestID := uuid.NewString()
	answer := make(chan string, 1)
	s.permissions[requestID] = acpPermission{answer: answer, options: options}
	timer := time.NewTimer(acpPermissionTimeout)
	tool := acpObject(msg.Params["toolCall"])
	if tool == nil {
		tool = map[string]any{}
	}
	s.emit(map[string]any{"kind": "permissionRequested", "requestId": requestID, "toolCall": capACP(tool), "options": options})
	go func() {
		defer timer.Stop()
		select {
		case <-s.ctx.Done():
			s.finishPermission(requestID, "", "cancelled")
		case <-proc.done:
			s.finishPermission(requestID, "", "cancelled")
		case <-timer.C:
			s.finishPermission(requestID, rejectOnce, "timedOut")
		case option := <-answer:
			replyACPPermission(proc, msg.ID, option)
			return
		}
		replyACPPermission(proc, msg.ID, <-answer)
	}()
}

func (s *bridgeSession) answerPermission(id, option string) {
	s.finishPermission(id, option, "answered")
}

func (s *bridgeSession) finishPermission(id, option, reason string) {
	s.permissionMu.Lock()
	defer s.permissionMu.Unlock()
	s.finishPermissionLocked(id, option, reason)
}

func (s *bridgeSession) finishPermissionLocked(id, option, reason string) {
	if request, exists := s.permissions[id]; exists {
		delete(s.permissions, id)
		if reason != "answered" {
			s.emit(map[string]any{"kind": "permissionResolved", "requestId": id, "optionId": nil, "reason": reason})
		} else if !slices.ContainsFunc(request.options, func(e any) bool { return acpObject(e)["optionId"] == option }) {
			option = ""
		}
		request.answer <- option
	}
}

func (s *bridgeSession) cancelPermissions() {
	s.permissionMu.Lock()
	defer s.permissionMu.Unlock()
	for id := range s.permissions {
		s.finishPermissionLocked(id, "", "cancelled")
	}
}
