package tsroutes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/approvals"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/inspector"
	"nocobase.local/server/internal/permissionsets"
	"nocobase.local/server/internal/tsquery"
)

type AuthorizationBinding struct {
	Startup         *AuthorizationStartup
	Service         *authorization.Service
	Permissions     func(*http.Request) (*authorization.Permissions, error)
	Roles           *permissionsets.Reader
	Inspector       *inspector.Binding
	Resources       []string
	OwnResources    bool
	Authentication  bool
	Dataset         *DemoDatasetBinding
	ScopedRead      authorization.Check
	Appearance      bool
	Scheduler       bool
	Files           bool
	Department      bool
	ApprovalDirectory *approvals.Directory
	Notice          bool
	Knowledge bool
 Mail bool
	APIKeys         bool
	Demo            bool
	Catalog         *collection.Catalog
	Collections     []string
	RelationTargets []string
	Selectors       []string
	SelectorQuery   *tsquery.Adapter
	Projections     map[string][]string
	ReadActions     map[authorization.Check]*AuthorizationBinding
	LinkedReads     map[string]LinkedRead
	scopes          map[authorization.Check][]actionScope
}

type permissionsKey struct{}

type resourceTitle authorization.Label

func (title *resourceTitle) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		return json.Unmarshal(data, &title.DefaultValue)
	}
	return json.Unmarshal(data, (*authorization.Label)(title))
}

type permissionPlacement struct {
	Section, Subsection, Group string
	Title                      resourceTitle
	Order                      *float64
}

type permissionHeading struct {
	Name, Parent string
	Title        resourceTitle
	Order        *float64
	Extend       bool
}

type permissionHeadings struct {
	Sections, Groups []permissionHeading
}

func catalogHeadings(items []permissionHeading) []authorization.CatalogHeading {
	out := make([]authorization.CatalogHeading, len(items))
	for i, item := range items {
		out[i] = authorization.CatalogHeading{Name: item.Name, Parent: item.Parent, Title: authorization.Label(item.Title), Extend: item.Extend}
		if item.Order != nil {
			out[i].Ordered, out[i].Order = true, *item.Order
		}
	}
	return out
}

type resourceDefinition struct {
	ID, Surface        string
	Placement          *permissionPlacement
	Collection         string
	Collections        map[string]string
	UsedOn             []authorization.PageLink
	Title, Description resourceTitle
	HumanOnly          *resourceTitle
	ActionOrder        []string
	Actions            map[string]struct {
		Title, Description resourceTitle
		HumanOnly          *resourceTitle
		AgentDefault       bool
		Risk               string
		Requires           []string
		DefaultFor         []string
		Scopes             []actionScope
	}
	LegacyAliases []struct {
		Type, ID string
		Actions  map[string]string
	}
}

func (b *AuthorizationBinding) register(definitions []json.RawMessage) error {
	for _, raw := range definitions {
		var resource resourceDefinition
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&resource); err != nil {
			return fmt.Errorf("invalid plugin resource: %w", err)
		}
		if b.OwnResources {
			id := authorization.Resource{Type: "resource", ID: resource.ID}
			if b.Service.HasResource(id) || len(resource.LegacyAliases) != 0 || resource.Collection != "" || len(resource.Collections) != 0 {
				return fmt.Errorf("unauthorized plugin resource %q", resource.ID)
			}
			b.Resources = append(b.Resources, resource.ID)
		}
		if !slices.Contains(b.Resources, resource.ID) || len(resource.Actions) == 0 || len(resource.ActionOrder) != len(resource.Actions) {
			return fmt.Errorf("unauthorized plugin resource %q", resource.ID)
		}
		for _, link := range resource.UsedOn {
			page := authorization.PageAccess(link.Page)
			if !slices.Contains(b.Resources, link.Page) {
				return fmt.Errorf("unauthorized plugin page %q", link.Page)
			}
			if b.Dataset != nil {
				if _, exists := b.Service.LookupAction(page); exists && !b.Dataset.actions[page] {
					return fmt.Errorf("demo dataset cannot claim page %q", link.Page)
				}
				b.Dataset.actions[page] = true
			}
			if _, exists := b.Service.LookupAction(page); !exists {
				if err := b.Service.Register(page, authorization.ActionOptions{}); err != nil {
					return err
				}
			}
		}
		aliases := map[string][]authorization.Check{}
		for _, alias := range resource.LegacyAliases {
			fileAlias := b.Files && resource.ID == "fileStorage" && alias.Type == "settings" && alias.ID == "file-storage" && len(alias.Actions) == 1 && alias.Actions["check"] == "check"
   mailAlias:=b.Mail&&resource.ID=="mail.team"&&alias.ID=="mail.management"&&alias.Type=="mail"&&alias.Actions==nil
			knowledgeAlias := b.Knowledge && resource.ID == "kb.knowledge" && alias.ID == resource.ID && alias.Type == "kb" && alias.Actions == nil
			approvalAlias := b.ApprovalDirectory != nil && (resource.ID == "approvalFlows.flows" || resource.ID == "approvalFlows.documents") && alias.ID == resource.ID && alias.Type == "approvalFlows" && alias.Actions == nil
			if !approvalAlias && !knowledgeAlias && !mailAlias && !fileAlias && (alias.ID != resource.ID || alias.Type != resource.Surface) {
				return errors.New("unrelated plugin resource alias")
			}
			if alias.Actions == nil {
				for _, name := range resource.ActionOrder {
					aliases[name] = append(aliases[name], authorization.Check{Resource: authorization.Resource{Type: alias.Type, ID: alias.ID}, Action: name})
				}
			}
			for from, to := range alias.Actions {
				if _, ok := resource.Actions[to]; !ok {
					return fmt.Errorf("unknown alias target %q", to)
				}
				aliases[to] = append(aliases[to], authorization.Check{Resource: authorization.Resource{Type: alias.Type, ID: alias.ID}, Action: from})
			}
		}
		for _, name := range resource.ActionOrder {
			action, found := resource.Actions[name]
			if !found {
				return fmt.Errorf("unknown plugin action %q", name)
			}
			if action.Risk != "" && action.Risk != "high" && action.Risk != "sensitive" {
				return fmt.Errorf("invalid risk for %s.%s", resource.ID, name)
			}
			options := authorization.ActionOptions{
				Surface: resource.Surface, ResourceTitle: authorization.Label(resource.Title), ResourceDescription: authorization.Label(resource.Description),
				Title: authorization.Label(action.Title), Description: authorization.Label(action.Description), Requires: action.Requires, Aliases: aliases[name],
				PageLinks: resource.UsedOn, DefaultFor: action.DefaultFor, AgentDefault: action.AgentDefault,
				HighRisk: action.Risk == "high", Sensitive: action.Risk == "sensitive",
			}
			if place := resource.Placement; place != nil {
				options.Section, options.Subsection = place.Section, place.Subsection
				options.SubsectionTitle, options.Group = authorization.Label(place.Title), place.Group
				options.PlacementOrder = math.MaxFloat64
				if place.Order != nil {
					options.PlacementOrder = *place.Order
				}
			}
			human := resource.HumanOnly
			if human == nil {
				human = action.HumanOnly
			}
			if human != nil {
				options.HumanOnly, options.HumanOnlyReason = true, authorization.Label(*human)
			}
			check := authorization.ActionAccess(resource.ID, name)
			options.CredentialAllowed = b.Knowledge || b.Mail || b.Notice && resource.ID == "notification" && (name == "read" || name == "manage" || name == "configure") || check == b.ScopedRead || b.APIKeys && (resource.ID == "apiKeys" && (name == "read" || name == "manage") || resource.ID == "personalApiKeys" && name == "create") || b.Files && resource.ID == "fileStorage" && (name == "read" || name == "check") || (b.Demo && (resource.ID == "demoMode.configuration" || resource.ID == "demoMode.data") || b.Appearance && resource.ID == "config.appearance" || b.Scheduler && resource.ID == schedulerResource || b.Department && resource.ID == "department") && (name == "read" || name == "manage")
			if b.ApprovalDirectory != nil {
				options.CredentialAllowed = resource.ID == "approvalFlows.flows" && (name == "view" || name == "manage" || name == "configure" || name == "delete") || resource.ID == "approvalFlows.documents" && (name == "view" || name == "manage")
			}
			if b.Authentication && resource.ID == "authentication.settings" {
				options.CredentialAllowed = name == "read" || name == "configure"
				if name == "configure" {
					options.Requires = []string{"read"}
				}
			}
			if b.Dataset != nil {
				b.Dataset.actions[check] = true
				options.CredentialAllowed = !options.HumanOnly
			}
			if err := b.bindScopes(check, resource, action.Scopes, &options); err != nil {
				return err
			}
			if err := b.Service.Register(check, options); err != nil {
				return err
			}
		}
	}
	return nil
}

type roleRequestKey struct{}
type assignmentKey struct{}
type definitionKey struct{}
type roleInspectionKey struct{}

func (b *AuthorizationBinding) check(ctx context.Context, method string, input json.RawMessage) (json.RawMessage, error) {
	permissions, _ := ctx.Value(permissionsKey{}).(*authorization.Permissions)
	frame, _ := ctx.Value(frameKey{}).(*permissionFrame)
	if b.Roles != nil && permissions != nil {
		path, _ := ctx.Value(roleRequestKey{}).(string)
		if inv, _ := ctx.Value(roleInspectionKey{}).(*inspector.Invocation); inv != nil && (method == "authorization.inspect" || method == "authorization.sets" || method == "authorization.options") {
			if !permissions.IsUnrestricted() {
				return nil, errors.New("unauthorized inspector request")
			}
			var data any
			var err error
			switch method {
			case "authorization.inspect":
				data, err = inv.Read(ctx, input)
			case "authorization.options":
				if path != "/authorization/inspector/options" {
					return nil, errors.New("unexpected inspector catalogue")
				}
				data, err = b.Roles.Options(ctx, permissions, false)
			case "authorization.sets":
				switch path {
				case "/authorization/inspector/subjects/:type", "/authorization/inspector/subjects/:type/resolve":
					data, err = b.Roles.Read(ctx, permissions, strings.Replace(path, "/inspector/", "/permissionSets/", 1), input)
				case "/authorization/inspector/configuredAccess":
					data, err = inv.Read(ctx, input)
				default:
					return nil, errors.New("unexpected inspector directory")
				}
			}
			if err != nil {
				return nil, err
			}
			return allowed(data)
		}
		var write interface {
			Call(context.Context, json.RawMessage) (any, error)
		}
		if assignment, _ := ctx.Value(assignmentKey{}).(*permissionsets.AssignmentWrite); assignment != nil && (method == "authorization.assignment" || method == "authorization.sets") {
			if err := permissions.Require(ctx, authorization.ActionAccess("authorization.roles", "assign")); err != nil {
				return nil, err
			}
			write = assignment
		} else if definition, _ := ctx.Value(definitionKey{}).(*permissionsets.DefinitionWrite); definition != nil && method == "authorization.definition" {
			write = definition
		}
		if write != nil {
			data, err := write.Call(ctx, input)
			if err != nil {
				var problem *apierror.Error
				if errors.As(err, &problem) {
					return allowed(map[string]any{"problem": problem.Payload("")})
				}
				return nil, err
			}
			return allowed(data)
		}
		switch method {
		case "authorization.identity":
			return allowed(map[string]any{"principal": permissions.Principal(), "keyScope": permissions.IsCredential()})
		case "authorization.sets":
			if err := permissions.Require(ctx, authorization.ActionAccess("authorization.roles", "view")); err != nil {
				return nil, err
			}
			data, err := b.Roles.Read(ctx, permissions, path, input)
			if err != nil {
				return nil, err
			}
			return allowed(data)
		case "authorization.options":
			var request struct{ RoleEditor bool }
			if err := json.Unmarshal(input, &request); err != nil {
				return nil, err
			}
			switch path {
			case "/authorization/permissionSets/options":
				if request.RoleEditor == permissions.IsCredential() {
					return nil, errors.New("invalid role editor")
				}
				if err := permissions.Require(ctx, authorization.ActionAccess("authorization.roles", "view")); err != nil {
					return nil, err
				}
			case "/authorization/permissionSets/grantableOptions":
				if request.RoleEditor || permissions.IsCredential() {
					return nil, errors.New("grantable catalogue requires a session")
				}
			default:
				return nil, errors.New("unexpected permission catalogue request")
			}
			data, err := b.Roles.Options(ctx, permissions, request.RoleEditor)
			if err != nil {
				return nil, err
			}
			return allowed(data)
		}
	}
	if method == "authorization.snapshot" && permissions != nil && (frame != nil || b.Roles != nil) {
		snapshot, err := permissions.Snapshot(ctx)
		if err != nil {
			return nil, err
		}
		return allowed(snapshot)
	}
	if (b.Knowledge || b.Department || b.Appearance || ctx.Value(organizationKey{}) != nil) && permissions != nil && method == "authorization.identity" {
		return allowed(map[string]any{"principal": permissions.Principal()})
	}
	if (b.OwnResources || b.APIKeys || b.Demo) && permissions != nil && method == "authorization.identity" {
		subjects, err := permissions.Subjects()
		if err != nil {
			return nil, err
		}
		return allowed(map[string]any{"principal": permissions.Principal(), "subjects": subjects})
	}
	if frame != nil && permissions != nil {
		switch method {
		case "authorization.identity":
			subjects, err := permissions.Subjects()
			if err != nil {
				return nil, err
			}
			return allowed(map[string]any{"principal": permissions.Principal(), "subjects": subjects})
		case "authorization.protection":
			var in struct{ Key string }
			if err := json.Unmarshal(input, &in); err != nil {
				return nil, err
			}
			return allowed(map[string]bool{"unrestricted": permissions.IsUnrestricted() && in.Key == b.Service.RootPermissionSet()})
		case "authorization.assignments":
			return frame.assignments(ctx, permissions)
		}
	}
	var check authorization.Check
	if permissions == nil || json.Unmarshal(input, &check) != nil || check.Resource.Type != "resource" || (!slices.Contains(b.Resources, check.Resource.ID) && b.ReadActions[check] == nil) {
		return nil, errors.New("invalid plugin permission check")
	}
	if b.Department && method == "authorization.departmentPolicy" && check == authorization.ActionAccess("users", "view") {
		if _, ok := ctx.Value(departmentPolicyKey{}).(authorization.RecordPolicy); !ok {
			return nil, errors.New("missing department account policy")
		}
		return allowed(map[string]bool{"read": true, "create": false, "update": false, "delete": false})
	}
	if method == "authorization.can" {
		allowed := permissions.Can(ctx, check)
		if call, _ := ctx.Value(schedulerKey{}).(*schedulerInvocation); call != nil {
			call.record(check, allowed)
		}
		return json.Marshal(map[string]bool{"allowed": allowed})
	}
	if frame != nil && (method == "authorization.policies" || method == "authorization.repository") {
		return b.policies(ctx, permissions, frame, check, method == "authorization.repository")
	}
	if method != "authorization.require" {
		return nil, errors.New("unsupported authorization operation")
	}
	return requireAction(ctx, permissions, check)
}

func requireAction(ctx context.Context, permissions *authorization.Permissions, check authorization.Check) (json.RawMessage, error) {
	decision := permissions.Authorize(ctx, check)
	if decision.Effect == authorization.Permit {
		return allowed(true)
	}
	decision.Conditions, decision.Slots = nil, nil
	return json.Marshal(map[string]authorization.Decision{"decision": decision})
}
