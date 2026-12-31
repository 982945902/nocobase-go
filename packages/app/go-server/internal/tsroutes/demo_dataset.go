package tsroutes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/demomode"
	"nocobase.local/server/internal/script"
	"nocobase.local/server/internal/tsquery"
)

type DemoDatasetBinding struct {
	Service *demomode.Service
	Grants  tsquery.Grants
	root    string
	actions map[authorization.Check]bool
}

type datasetVariant struct {
	Language, TimeZone string
	Steps              []struct {
		Key    string
		Weight float64
	}
}
type datasetSpec struct {
	ID       string
	Variants []datasetVariant
	Counts   bool
	Answers  []string
}
type datasetKey struct{}
type datasetCall struct {
	owner       *DemoDatasetBinding
	op          *demomode.DatasetOperation
	method      string
	sets, users map[string]bool
}

func (s *serviceRuntime) registerDataset(ctx context.Context, spec *datasetSpec) error {
	b := s.options.DemoDataset
	if b != nil {
		b.actions = make(map[authorization.Check]bool)
	}
	if spec == nil {
		if b != nil && b.Service.Enabled() {
			return errors.New("pluginDemoDataset owner did not register a dataset")
		}
		return nil
	}
	if b == nil || !b.Service.Enabled() || s.options.Authorization == nil || !s.options.Authorization.OwnResources || s.options.Query == nil {
		return errors.New("demo dataset registration requires pluginDemoDataset and authorized business tables")
	}
	b.root = s.options.Authorization.Service.RootPermissionSet()
	var accounts [][]demomode.Account
	if err := s.isolatedRead(script.Maintenance(ctx), map[string]any{"demoDataset": map[string]string{"method": "accounts"}}, &accounts); err != nil || len(accounts) != len(spec.Variants) {
		return errors.New("invalid demo dataset accounts")
	}
	d := demomode.Dataset{ID: spec.ID}
	variants := make(map[string]int, len(spec.Variants))
	for i, v := range spec.Variants {
		if _, err := time.LoadLocation(v.TimeZone); err != nil {
			return errors.New("invalid demo time zone")
		}
		seen := map[string]bool{}
		for _, step := range v.Steps {
			if step.Key == "" || seen[step.Key] || step.Weight <= 0 {
				return errors.New("invalid demo step")
			}
			seen[step.Key] = true
		}
		variants[v.Language] = i
		d.Languages = append(d.Languages, v.Language)
	}
	d.TimeZone = func(lang string) string { return spec.Variants[variants[lang]].TimeZone }
	d.Accounts = func(lang string) []demomode.Account { return accounts[variants[lang]] }
	d.Steps = func(lang string) []demomode.DatasetStep {
		list := spec.Variants[variants[lang]].Steps
		steps := make([]demomode.DatasetStep, len(list))
		// Steps share only identities created by this import, never by a previous run.
		sets, users := map[string]bool{}, map[string]bool{}
		for index, step := range list {
			steps[index] = demomode.DatasetStep{Key: step.Key, Weight: step.Weight, Run: func(ctx context.Context, op *demomode.DatasetOperation) error {
				call := datasetCall{owner: b, op: op, method: "run", sets: sets, users: users}
				return s.invokeDataset(ctx, &call, index, nil)
			}}
		}
		return steps
	}
	d.Clear = func(ctx context.Context, op *demomode.DatasetOperation) error {
		return s.invokeDataset(tsquery.AllowDatasetClear(ctx), &datasetCall{owner: b, op: op, method: "clear"}, 0, nil)
	}
	if spec.Counts {
		d.Counts = func(ctx context.Context, op *demomode.DatasetOperation) (map[string]int, error) {
			var counts map[string]int
			err := s.invokeDataset(ctx, &datasetCall{owner: b, op: op, method: "counts"}, 0, &counts)
			return counts, err
		}
	}
	if len(spec.Answers) > 0 {
		d.Answers = []demomode.ModelAnswer{s.demoAnswer}
	}
	return b.Service.RegisterDataset(d)
}

func (s *serviceRuntime) demoAnswer(ctx context.Context, req demomode.ModelRequest) (demomode.ModelReply, bool, error) {
	var reply *struct {
		Text      string
		ToolCalls []demomode.ModelCall
	}
	err := s.isolatedRead(ctx, map[string]any{"demoDataset": map[string]any{"method": "answer", "request": req}}, &reply)
	if err != nil || reply == nil {
		return demomode.ModelReply{}, false, err
	}
	return demomode.ModelReply{Text: reply.Text, Calls: reply.ToolCalls}, true, nil
}

func (s *serviceRuntime) invokeDataset(ctx context.Context, c *datasetCall, index int, counts *map[string]int) error {
	o := c.op
	input := map[string]any{"method": c.method, "language": o.Language, "actorId": o.ActorID, "data": o.Data()}
	if c.method == "run" {
		input["startedAt"], input["step"] = o.StartedAt, index
	} else {
		records, err := o.Records(ctx)
		if err != nil {
			return err
		}
		type record struct {
			Collection string `json:"collection"`
			RecordID   string `json:"recordId"`
		}
		items := make([]record, 0, len(records))
		for _, r := range records {
			if _, ok := c.owner.Grants[r.Collection]; ok {
				items = append(items, record{r.Collection, r.RecordID})
			}
		}
		input["records"] = items
	}
	var done bool
	var result any = &done
	if counts != nil {
		result = counts
	}
	ctx = context.WithValue(script.Maintenance(ctx), datasetKey{}, c)
	if err := s.invokeJSON(ctx, map[string]any{"demoDataset": input}, result); err != nil {
		return fmt.Errorf("demo dataset %s failed: %w", c.method, err)
	}
	if counts == nil && !done {
		return errors.New("incomplete dataset callback")
	}
	return nil
}

var errDatasetAccess = errors.New("operation outside demo dataset grant")

func (g *providerGeneration) datasetHost(ctx context.Context, c *datasetCall, method string, raw json.RawMessage) (json.RawMessage, error) {
	if c.owner != g.runtime.options.DemoDataset || c.owner == nil {
		return nil, errDatasetAccess
	}
	if strings.HasPrefix(method, "tsquery.") {
		if c.method == "counts" {
			var q struct{ Operation string }
			if method != "tsquery.execute" || json.Unmarshal(raw, &q) != nil || q.Operation != "select" {
				return nil, errDatasetAccess
			}
		}
		return g.dispatchHost(ctx, method, raw)
	}
	if method == "runtime.randomUUID" {
		return g.dispatchHost(ctx, method, raw)
	}
	value, err := c.call(ctx, method, raw)
	if err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

func (c *datasetCall) call(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	if c.method != "run" && c.method != "clear" {
		return nil, errDatasetAccess
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if method == "dataset.progress" {
		var p struct{ Fraction *float64 }
		if decoder.Decode(&p) != nil || p.Fraction == nil {
			return nil, errDatasetAccess
		}
		return nil, c.op.Progress(ctx, *p.Fraction)
	}
	if c.method != "run" {
		return nil, errDatasetAccess
	}
	switch method {
	case "dataset.setData":
		var patch map[string]any
		if decoder.Decode(&patch) == nil && patch != nil {
			return nil, c.op.SetData(ctx, patch)
		}
	case "dataset.track":
		var p struct {
			Collection, Key string
			IDs             []string
		}
		if decoder.Decode(&p) == nil && p.Key != "" && !strings.HasPrefix(p.Collection, "@") && slices.Contains(c.owner.Grants[p.Collection].Insert, p.Key) {
			return nil, c.op.Track(ctx, p.Collection, p.Key, p.IDs...)
		}
	case "dataset.createPermissionSet":
		var p struct {
			Key, Title string
			Grants     []authorization.Grant
		}
		if decoder.Decode(&p) != nil || p.Key == authorization.RootSet || p.Key == authorization.MemberSet || p.Key == c.owner.root || strings.TrimSpace(p.Key) != p.Key || p.Key == "" {
			break
		}
		for _, grant := range p.Grants {
			if len(grant.Actions) == 0 {
				return nil, errDatasetAccess
			}
			for _, action := range grant.Actions {
				if !c.owner.actions[authorization.Check{Resource: grant.Resource, Action: action.Action}] || len(action.Policy) != 0 {
					return nil, errDatasetAccess
				}
			}
		}
		if err := c.op.CreatePermissionSet(ctx, p.Key, p.Title, p.Grants); err != nil {
			return nil, err
		}
		c.sets[p.Key] = true
		return nil, nil
	case "dataset.createAccount":
		var p demomode.AccountSpec
		if decoder.Decode(&p) != nil {
			break
		}
		for _, key := range p.PermissionSets {
			if !c.sets[key] {
				return nil, errDatasetAccess
			}
		}
		id, err := c.op.CreateAccount(ctx, p)
		if err != nil {
			return nil, err
		}
		c.users[id] = true
		return id, nil
	case "dataset.assignPermissionSet":
		var p struct{ UserID, PermissionSet string }
		if decoder.Decode(&p) == nil && c.sets[p.PermissionSet] && (c.users[p.UserID] || p.UserID == c.op.ActorID) {
			return nil, c.op.AssignPermissionSet(ctx, p.UserID, p.PermissionSet)
		}
	}
	return nil, errDatasetAccess
}
