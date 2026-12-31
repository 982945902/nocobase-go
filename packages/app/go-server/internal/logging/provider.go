package logging

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// Provider manages the application's named loggers and their destinations. Its zero pointer is silent.
type Provider struct {
	mu             sync.RWMutex
	closed         bool
	defaultName    string
	defaults       loggerSettings
	named          map[string]loggerSettings
	loggers        map[string]*slog.Logger
	levels         map[string]levelSpec
	custom         map[slog.Level]levelSpec
	override       *levelSpec
	namedOverrides map[string]levelSpec
	console        io.Writer
	pretty, color  bool
	diagnostic     io.Writer
	reported       map[string]bool
	journals       map[string]*journalDirectory
	policy         journalPolicy
	now            func() time.Time
}

type loggerSettings struct {
	enabled   bool
	level     levelSpec
	bindings  map[string]any
	redaction redaction
	directory string
	filename  string
}

func New(options Options) (*Provider, error) {
	cfg := options.Config
	p := &Provider{defaultName: cfg.Default, loggers: make(map[string]*slog.Logger), named: make(map[string]loggerSettings), levels: make(map[string]levelSpec), custom: make(map[slog.Level]levelSpec), namedOverrides: make(map[string]levelSpec), journals: make(map[string]*journalDirectory), reported: make(map[string]bool), now: time.Now}
	if p.defaultName == "" {
		p.defaultName = defaultLogger
	}
	for _, spec := range builtInLevels {
		p.levels[spec.name] = spec
	}
	p.levels["silent"] = levelSpec{name: "silent"}
	for index, name := range slices.Sorted(maps.Keys(cfg.CustomLevels)) {
		value := cfg.CustomLevels[name]
		if _, exists := p.levels[name]; exists || name == "" || value <= 0 {
			return nil, fmt.Errorf("invalid logging custom level")
		}
		spec := levelSpec{name: name, value: slog.Level(1000 + index), weight: value}
		p.levels[name], p.custom[spec.value] = spec, spec
	}
	var err error
	p.policy, err = filePolicy(cfg.File)
	if err != nil {
		return nil, err
	}
	directory := cfg.File.Directory
	if directory == "" {
		directory = options.Directory
	}
	name := cfg.File.Name
	if name == "" {
		name = "app"
	}
	if !fileName.MatchString(name) {
		return nil, fmt.Errorf("invalid logging file name")
	}
	if !get(cfg.File.Enabled, true) {
		directory = ""
	}
	bindings := make(map[string]any, len(cfg.Base)+2)
	if options.AppID != "" {
		bindings["service"] = "app"
	}
	maps.Copy(bindings, cfg.Base)
	if options.AppID != "" {
		bindings["appId"] = options.AppID
	}
	p.defaults, err = p.settings(cfg.LoggerConfig, loggerSettings{enabled: true, level: p.levels["info"], directory: directory, filename: name, bindings: bindings})
	if err != nil {
		return nil, err
	}
	p.named["request"] = p.defaults
	request := p.named["request"]
	request.filename = "request"
	p.named["request"] = request
	for loggerName, entry := range cfg.Loggers {
		settings, ok := p.named[loggerName]
		if !ok {
			settings = p.defaults
		}
		if entry.File.Name != "" {
			if !fileName.MatchString(entry.File.Name) {
				return nil, fmt.Errorf("invalid logging file name for logger %q", loggerName)
			}
			settings.filename = entry.File.Name
		}
		if get(cfg.File.Enabled, true) && get(entry.File.Enabled, true) {
			if entry.File.Directory != "" {
				settings.directory = entry.File.Directory
			}
		} else {
			settings.directory = ""
		}
		settings.bindings = maps.Clone(entry.Base)
		if settings.bindings == nil {
			settings.bindings = make(map[string]any, len(bindings))
		}
		maps.Copy(settings.bindings, bindings)
		p.named[loggerName], err = p.settings(entry.LoggerConfig, settings)
		if err != nil {
			return nil, err
		}
	}
	if cfg.Console.Stream != "" && cfg.Console.Stream != "stdout" && cfg.Console.Stream != "stderr" {
		return nil, fmt.Errorf("logging.console.stream must be stdout or stderr")
	}
	p.diagnostic = getWriter(options.ErrorWriter, os.Stderr)
	if get(cfg.Console.Enabled, get(cfg.Pretty, true)) {
		stream := os.Stdout
		if cfg.Console.Stream == "stderr" {
			stream = os.Stderr
		}
		p.console = getWriter(options.ConsoleWriter, stream)
		p.pretty = get(cfg.Console.Pretty, get(cfg.Pretty, false))
		if p.pretty {
			p.color = consoleColor(cfg.Console.Color, p.console)
		}
	}
	if cfg.File.MaxSizeMB != nil {
		p.report("logging.file.maxSizeMB is deprecated; use maxTotalSizeMB", nil)
	}
	return p, nil
}

func getWriter(writer, fallback io.Writer) io.Writer {
	if writer != nil {
		return writer
	}
	return fallback
}

func (p *Provider) settings(c LoggerConfig, defaults loggerSettings) (loggerSettings, error) {
	if len(c.Transport) != 0 && string(c.Transport) != "null" && string(c.Transport) != "false" {
		return loggerSettings{}, fmt.Errorf("logging.transport requires the JavaScript runtime; configure file and console destinations")
	}
	defaults.enabled = get(c.Enabled, defaults.enabled)
	if c.Level != "" {
		spec, ok := p.levels[c.Level]
		if !ok {
			return loggerSettings{}, fmt.Errorf("unsupported logging level %q", c.Level)
		}
		defaults.level = spec
	}
	if len(c.Redact) != 0 {
		rules, err := parseRedaction(c.Redact)
		if err != nil {
			return loggerSettings{}, err
		}
		defaults.redaction = rules
	}
	if defaults.directory != "" {
		absolute, err := filepath.Abs(defaults.directory)
		if err != nil {
			return loggerSettings{}, fmt.Errorf("invalid logging directory: %w", err)
		}
		defaults.directory = absolute
	}
	return defaults, nil
}

var silentLogger = slog.New(slog.DiscardHandler)

// Logger returns the default or named slog logger. Child loggers share live level changes.
func (p *Provider) Logger(name ...string) *slog.Logger {
	if p == nil {
		return silentLogger
	}
	selected := p.defaultName
	if len(name) > 0 && name[0] != "" {
		selected = name[0]
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return silentLogger
	}
	if logger := p.loggers[selected]; logger != nil {
		return logger
	}
	settings, ok := p.named[selected]
	if !ok {
		settings = p.defaults
	}
	logger := slog.New(&logHandler{provider: p, name: selected, settings: settings})
	p.loggers[selected] = logger
	return logger
}

// Level resolves a configured level for use with slog.Logger.Log.
func (p *Provider) Level(name string) (slog.Level, bool) {
	if p == nil {
		return 0, false
	}
	spec, ok := p.levels[name]
	return spec.value, ok && name != "silent"
}

// SetLevel changes all loggers, or just the named logger. A global change replaces earlier named changes.
func (p *Provider) SetLevel(level string, name ...string) error {
	if p == nil {
		return nil
	}
	spec, ok := p.levels[level]
	if !ok {
		return fmt.Errorf("unsupported logging level %q", level)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	if len(name) == 0 {
		p.override = new(spec)
		clear(p.namedOverrides)
	} else {
		p.namedOverrides[name[0]] = spec
	}
	return nil
}

// Close waits for in-flight writes, releases journal ownership and makes existing loggers silent.
func (p *Provider) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.closed {
		p.closed = true
		for directory, journal := range p.journals {
			releaseJournal(directory, journal)
		}
		clear(p.journals)
		clear(p.loggers)
	}
	return nil
}

func (p *Provider) report(message string, err error) {
	if p.reported[message] {
		return
	}
	p.reported[message] = true
	if err != nil {
		message += ": " + sanitizeText(err.Error(), 0)
	}
	_, _ = fmt.Fprintln(p.diagnostic, message)
}

type attributeGroup struct {
	path  []string
	attrs []slog.Attr
}

type logHandler struct {
	provider *Provider
	name     string
	settings loggerSettings
	path     []string
	groups   []attributeGroup
}

func (h *logHandler) recordLevel(level slog.Level) levelSpec {
	if spec, ok := h.provider.custom[level]; ok {
		return spec
	}
	for index := len(builtInLevels) - 1; index >= 0; index-- {
		spec := builtInLevels[index]
		if level >= spec.value {
			return spec
		}
	}
	return builtInLevels[0]
}

func (h *logHandler) enabled(level levelSpec) bool {
	p := h.provider
	if p.closed || !h.settings.enabled || (p.console == nil && h.settings.directory == "") {
		return false
	}
	minimum := h.settings.level
	if named, ok := p.namedOverrides[h.name]; ok {
		minimum = named
	} else if p.override != nil {
		minimum = *p.override
	}
	return minimum.name != "silent" && level.weight >= minimum.weight
}

func (h *logHandler) Enabled(_ context.Context, level slog.Level) bool {
	h.provider.mu.RLock()
	defer h.provider.mu.RUnlock()
	return h.enabled(h.recordLevel(level))
}

func (h *logHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clone := *h
	clone.groups = append(slices.Clone(h.groups), attributeGroup{h.path, attrs})
	return &clone
}

func (h *logHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	clone := *h
	clone.path = append(slices.Clone(h.path), name)
	return &clone
}

func (h *logHandler) Handle(ctx context.Context, record slog.Record) error {
	p := h.provider
	level := h.recordLevel(record.Level)
	at := p.now()
	entry := maps.Clone(h.settings.bindings)
	for _, group := range h.groups {
		addGroup(entry, group.path, group.attrs)
	}
	if record.NumAttrs() != 0 {
		group := groupFields(entry, h.path)
		record.Attrs(func(attr slog.Attr) bool {
			addAttr(group, attr)
			return true
		})
	}
	if request, ok := ctx.Value(requestLoggerKey{}).(requestLogContext); ok {
		entry["requestId"] = request.id
	}
	entry["logger"], entry["level"] = h.name, level.weight
	entry["time"], entry["msg"] = at.UTC().Format("2006-01-02T15:04:05.000Z"), record.Message
	entry = sanitizeEntry(entry, h.settings.redaction)
	jsonLine := serializeEntry(entry)

	p.mu.Lock()
	defer p.mu.Unlock()
	if !h.enabled(level) {
		return nil
	}
	if directory := h.settings.directory; directory != "" {
		journal := p.journals[directory]
		if journal == nil {
			journal = acquireJournal(directory)
			p.journals[directory] = journal
		}
		if err := journal.write(directory, h.settings.filename, at, jsonLine, p.policy); err != nil {
			p.report("Log file output failed", err)
		}
	}
	if p.console != nil {
		line := jsonLine
		if p.pretty {
			line = prettyEntry(entry, at, level, p.color)
		}
		if _, err := p.console.Write(line); err != nil {
			p.report("Log console output failed", err)
		}
	}
	return nil
}

func addGroup(entry map[string]any, path []string, attrs []slog.Attr) {
	if len(attrs) == 0 {
		return
	}
	group := groupFields(entry, path)
	for _, attr := range attrs {
		addAttr(group, attr)
	}
}

func groupFields(entry map[string]any, path []string) map[string]any {
	for _, key := range path {
		group, _ := entry[key].(map[string]any)
		if group == nil {
			group = make(map[string]any)
		} else {
			group = maps.Clone(group)
		}
		entry[key] = group
		entry = group
	}
	return entry
}

func addAttr(group map[string]any, attr slog.Attr) {
	attr.Value = attr.Value.Resolve()
	if attr.Equal(slog.Attr{}) {
		return
	}
	if attr.Value.Kind() != slog.KindGroup {
		group[attr.Key] = attr.Value.Any()
	} else if attr.Key == "" {
		addGroup(group, nil, attr.Value.Group())
	} else {
		addGroup(group, []string{attr.Key}, attr.Value.Group())
	}
}
