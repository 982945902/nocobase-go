package distribution

import (
	"encoding/json"
	"net/http"

	"nocobase.local/server/internal/agents/host"
)

// MCPAccess shares the live configuration and generated stock catalog used by the settings routes.
type MCPAccess struct{ server server }

func NewMCPAccess(h *host.Host) MCPAccess {
	return MCPAccess{server{h: h, catalog: loadCatalog(h)}}
}

type MCPSettings struct {
	Enabled, ReadOnly bool
	ExcludedModules   []string
}

func (a MCPAccess) Settings(r *http.Request) (MCPSettings, error) {
	return a.settings(r, "mcp")
}

func (a MCPAccess) CLISettings(r *http.Request) (MCPSettings, error) {
	return a.settings(r, "cli")
}

func (a MCPAccess) settings(r *http.Request, section string) (MCPSettings, error) {
	current, err := a.server.readSettings(r, section)
	return MCPSettings{current.Enabled, current.ReadOnly, current.ExcludedModules}, err
}

func (a MCPAccess) Catalog() (commands, modules []json.RawMessage, err error) {
	c, err := a.server.catalog()
	if err != nil {
		return nil, nil, err
	}
	commands = make([]json.RawMessage, 0, len(c.Commands))
	for _, cmd := range c.Commands {
		commands = append(commands, cmd.raw)
	}
	modules = make([]json.RawMessage, 0, len(c.MCPModules))
	for _, m := range c.MCPModules {
		raw, err := json.Marshal(m)
		if err != nil {
			return nil, nil, err
		}
		modules = append(modules, raw)
	}
	return commands, modules, nil
}
