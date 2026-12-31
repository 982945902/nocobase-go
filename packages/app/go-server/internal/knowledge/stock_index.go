package knowledge

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/models"
)

type stockIndexer struct {
	instances map[string]stockInstance
	jobs      bool
	embedding *embeddingGateway
}

type embeddingGateway struct {
	catalog  func(context.Context) ([]models.EmbeddingService, error)
	identity func(context.Context, models.ModelRef) (models.EmbeddingIdentity, error)
	embed    func(context.Context, models.ModelRef, []string, bool) ([][]float32, error)
}

type stockInstance struct {
	info         IndexInstance
	file         string
	pg           *pgx.ConnConfig
	schema       string
	table        string
	resourceHash string
}

type indexPlan struct {
	Config                                  IndexConfig
	Type                                    string
	ConfigHash, ResourceHash, EmbeddingHash string
	Dimension                               *int
}

type indexPlanner interface {
	plan(context.Context, IndexConfig) (indexPlan, error)
}

var indexInstanceName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
var indexSchema = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)
var indexTable = regexp.MustCompile(`^[a-z][a-z0-9_]{0,19}$`)

func newStockIndexer(h *host.Host) (*stockIndexer, error) {
	stock := &stockIndexer{instances: map[string]stockInstance{}}
	if h.Config.HasPlugin("agents") {
		stock.embedding = &embeddingGateway{
			catalog: func(ctx context.Context) ([]models.EmbeddingService, error) { return models.EmbeddingCatalog(ctx, h) },
			identity: func(ctx context.Context, model models.ModelRef) (models.EmbeddingIdentity, error) {
				return models.ResolveEmbeddingModel(ctx, h, model)
			},
			embed: func(ctx context.Context, model models.ModelRef, input []string, query bool) ([][]float32, error) {
				return models.Embed(ctx, h, model, input, query)
			},
		}
	}
	raw := h.Config.Setting("knowledge.indexing").Value
	if raw == nil {
		return stock, nil
	}
	configured, ok := raw.(map[string]any)
	if !ok || len(configured) > 100 {
		return nil, errors.New("knowledge.indexing must contain up to 100 named instances")
	}
	for _, key := range keys(configured) {
		fields, ok := configured[key].(map[string]any)
		if !ok || !indexInstanceName.MatchString(key) || key == "constructor" || key == "prototype" {
			return nil, fmt.Errorf("invalid knowledge indexing instance %q", key)
		}
		name, typ := strings.TrimSpace(str(fields["name"])), str(fields["type"])
		if name == "" || chars(name) > 100 {
			return nil, fmt.Errorf("invalid knowledge indexing instance name for %q", key)
		}
		item := stockInstance{info: IndexInstance{Key: key, Name: name, Type: typ, Channels: []IndexChannel{{"vector", "vector"}}, Available: true}}
		switch typ {
		case "sqlite-vec":
			file := strings.TrimSpace(str(fields["file"]))
			if file == "" || file == ":memory:" || strings.ContainsRune(file, 0) || len(fields) != 3 {
				return nil, fmt.Errorf("knowledge indexing instance %q requires a SQLite file", key)
			}
			item.resourceHash = canonicalHash(record{"file": file})
			if !filepath.IsAbs(file) {
				file = filepath.Join(h.Config.Paths.Storage, file)
			}
			item.file = filepath.Clean(file)
		case "pgvector":
			if err := item.configurePostgres(fields); err != nil {
				return nil, fmt.Errorf("knowledge indexing instance %q: %w", key, err)
			}
		default:
			return nil, fmt.Errorf("unknown knowledge indexing instance type %q", typ)
		}
		stock.instances[key] = item
	}
	return stock, nil
}

func (instance *stockInstance) configurePostgres(options record) error {
	for name := range options {
		switch name {
		case "name", "type", "url", "host", "port", "database", "user", "password", "ssl", "schema", "table":
		default:
			return fmt.Errorf("unknown pgvector option %q", name)
		}
	}
	instance.schema, instance.table = str(options["schema"]), str(options["table"])
	if instance.schema == "" {
		instance.schema = "public"
	}
	if instance.table == "" {
		instance.table = "knowledge"
	}
	if !indexSchema.MatchString(instance.schema) || !indexTable.MatchString(instance.table) {
		return errors.New("invalid pgvector schema or table")
	}
	var locator *url.URL
	if raw := str(options["url"]); raw != "" {
		parsed, err := url.Parse(raw)
		if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") || parsed.Fragment != "" {
			return errors.New("invalid pgvector URL")
		}
		for _, key := range []string{"host", "port", "database", "user", "password"} {
			if _, ok := options[key]; ok {
				return errors.New("use the pgvector URL or connection fields")
			}
		}
		locator = parsed
	} else {
		hostname, user, db := strings.TrimSpace(str(options["host"])), strings.TrimSpace(str(options["user"])), strings.TrimSpace(str(options["database"]))
		if hostname == "" || user == "" || db == "" {
			return errors.New("pgvector requires the host, user and database")
		}
		port := 5432
		if value, ok := options["port"]; ok {
			port = integer(value)
			if port < 1 || port > 65535 {
				return errors.New("invalid pgvector port")
			}
		}
		locator = &url.URL{Scheme: "postgres", Host: "localhost", Path: "/" + db, User: url.UserPassword(user, str(options["password"])), RawQuery: url.Values{"host": {hostname}, "port": {strconv.Itoa(port)}, "sslmode": {"disable"}}.Encode()}
	}
	params := locator.Query()
	for key := range params {
		switch key {
		case "host", "port", "user", "password", "dbname", "sslmode":
		default:
			return errors.New("unsupported pgvector connection URL option")
		}
	}
	hostname := params.Get("host")
	if hostname == "" {
		hostname = locator.Hostname()
	}
	user := params.Get("user")
	if user == "" && locator.User != nil {
		user = locator.User.Username()
	}
	port := params.Get("port")
	if port == "" {
		port = locator.Port()
	}
	if port == "" {
		port = "5432"
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 || hostname == "" || user == "" {
		return errors.New("invalid pgvector locator")
	}
	db := strings.TrimPrefix(locator.Path, "/")
	if db == "" {
		db = user
	}
	if name := params.Get("dbname"); name != "" {
		db = name
	}
	params.Set("host", hostname)
	params.Set("port", strconv.Itoa(portNumber))
	params.Set("user", user)
	params.Set("dbname", db)
	params.Set("passfile", "")
	if params.Get("sslmode") == "" {
		params.Set("sslmode", "disable")
	}
	if cfg, ok := options["ssl"]; ok && cfg != false {
		params.Set("sslmode", "require")
	} else if ok {
		params.Set("sslmode", "disable")
	}
	locator.RawQuery = params.Encode()
	configuration, err := pgx.ParseConfigWithOptions(locator.String(), pgx.ParseConfigOptions{ParseConfigOptions: pgconn.ParseConfigOptions{ConnStringAllowedKeys: []string{"host", "port", "user", "password", "dbname", "sslmode", "passfile"}}})
	if err != nil {
		return errors.New("invalid pgvector connection options")
	}
	if opts, ok := options["ssl"].(map[string]any); ok {
		cfg, err := postgresTLS(hostname, opts)
		if err != nil {
			return err
		}
		configuration.TLSConfig = cfg
		configuration.Fallbacks = nil
	} else if ssl, ok := options["ssl"]; ok && ssl != false {
		return errors.New("invalid pgvector SSL options")
	}
	configuration.ConnectTimeout = 10 * time.Second
	configuration.RuntimeParams = map[string]string{"statement_timeout": "10000", "lock_timeout": "5000", "search_path": "pg_catalog"}
	instance.pg = configuration
	instance.resourceHash = canonicalHash(record{"host": hostname, "port": strconv.Itoa(portNumber), "database": db, "user": user, "schema": instance.schema, "table": instance.table})
	return nil
}

func postgresTLS(host string, fields record) (*tls.Config, error) {
	for name := range fields {
		switch name {
		case "rejectUnauthorized", "ca", "cert", "key":
		default:
			return nil, errors.New("invalid pgvector TLS option")
		}
	}
	cfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	if value, exists := fields["rejectUnauthorized"]; exists {
		verify, ok := value.(bool)
		if !ok {
			return nil, errors.New("invalid pgvector TLS verification setting")
		}
		cfg.InsecureSkipVerify = !verify
	}
	if ca := str(fields["ca"]); ca != "" {
		cfg.RootCAs = x509.NewCertPool()
		if !cfg.RootCAs.AppendCertsFromPEM([]byte(ca)) {
			return nil, errors.New("invalid pgvector CA certificate")
		}
	}
	if cert, key := str(fields["cert"]), str(fields["key"]); cert != "" || key != "" {
		credentials, err := tls.X509KeyPair([]byte(cert), []byte(key))
		if err != nil {
			return nil, errors.New("invalid pgvector TLS client certificate")
		}
		cfg.Certificates = []tls.Certificate{credentials}
	}
	return cfg, nil
}

func canonicalHash(value any) string {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
	return checksum(strings.TrimSuffix(encoded.String(), "\n"))
}

func (s *stockIndexer) Instances(context.Context) ([]IndexInstance, error) {
	items := make([]IndexInstance, 0, len(s.instances))
	sorted := make(record, len(s.instances))
	for key := range s.instances {
		sorted[key] = nil
	}
	for _, key := range keys(sorted) {
		items = append(items, s.instances[key].info)
	}
	return items, nil
}
func (s *stockIndexer) EmbeddingModels(ctx context.Context) ([]EmbeddingService, error) {
	if s.embedding == nil {
		return []EmbeddingService{}, nil
	}
	catalog, err := s.embedding.catalog(ctx)
	if err != nil {
		return nil, err
	}
	results := make([]EmbeddingService, len(catalog))
	for i, service := range catalog {
		out := EmbeddingService{Name: service.Name, Title: service.Title, Provider: service.Provider, Models: make([]EmbeddingModel, len(service.Models))}
		for j, model := range service.Models {
			out.Models[j] = EmbeddingModel{model.Value, model.Label, model.Dimensions}
		}
		results[i] = out
	}
	return results, nil
}
func (s *stockIndexer) Validate(ctx context.Context, config IndexConfig) error {
	_, err := s.plan(ctx, config)
	return err
}
func parseEmbedding(config IndexConfig, instance stockInstance) (models.ModelRef, error) {
	fields, ok := config.Options["embedding"].(map[string]any)
	if !ok || len(fields) != 2 {
		return models.ModelRef{}, invalid("INDEXING_OPTIONS_INVALID", "An embedding service and model are required.")
	}
	for key, value := range config.Options {
		if key == "embedding" {
			continue
		}
		if key != "table" || instance.pg == nil || !indexTable.MatchString(str(value)) {
			return models.ModelRef{}, invalid("INDEXING_OPTIONS_INVALID", "Invalid indexing options.")
		}
	}
	service, model := strings.TrimSpace(str(fields["modelService"])), strings.TrimSpace(str(fields["model"]))
	if service == "" || model == "" || chars(service) > 100 || chars(model) > 200 {
		return models.ModelRef{}, invalid("INDEXING_OPTIONS_INVALID", "Invalid embedding service or model.")
	}
	return models.ModelRef{ModelService: service, Model: model}, nil
}
func (s *stockIndexer) plan(ctx context.Context, config IndexConfig) (indexPlan, error) {
	instance, ok := s.instances[config.Key]
	if !ok {
		return indexPlan{}, invalid("INDEXING_INSTANCE_UNKNOWN", "Unknown indexing instance.")
	}
	model, err := parseEmbedding(config, instance)
	if err != nil {
		return indexPlan{}, err
	}
	if s.embedding == nil {
		return indexPlan{}, invalid("INDEXING_MODEL_UNKNOWN", "Embedding is unavailable.")
	}
	details, err := s.embedding.identity(ctx, model)
	if errors.Is(err, models.ErrEmbeddingModelUnknown) {
		return indexPlan{}, invalid("INDEXING_MODEL_UNKNOWN", "Unknown Embedding model.")
	}
	if err != nil {
		return indexPlan{}, err
	}
	identity := record{"provider": details.Provider, "baseUrl": details.BaseURL, "modelService": model.ModelService, "model": model.Model, "encoding": "kb-chunk-text-v1", "dimensions": details.Dimensions}
	if details.Provider == "alibaba" {
		identity["embeddingTransport"] = "openai-compatible-v1"
	}
	config.Options = map[string]any{"embedding": map[string]any{"modelService": model.ModelService, "model": model.Model}}
	embeddingHash := canonicalHash(identity)
	configHash := canonicalHash(record{"type": instance.info.Type, "contractVersion": 1, "options": config.Options, "resourceHash": instance.resourceHash, "embeddingHash": embeddingHash, "encoding": "kb-chunk-text-v1"})
	return indexPlan{config, instance.info.Type, configHash, instance.resourceHash, embeddingHash, details.Dimensions}, nil
}

func (s *stockIndexer) resource(g IndexGeneration) (stockInstance, error) {
	instance, ok := s.instances[g.Config.Key]
	if !ok || g.ResourceHash != instance.resourceHash || (g.Type != "" && g.Type != instance.info.Type) {
		return stockInstance{}, invalid("INDEXING_UNAVAILABLE", "Knowledge index storage is unavailable.")
	}
	return instance, nil
}
func (s *stockIndexer) currentPlan(ctx context.Context, g IndexGeneration) (stockInstance, indexPlan, error) {
	instance, err := s.resource(g)
	if err != nil {
		return stockInstance{}, indexPlan{}, err
	}
	plan, err := s.plan(ctx, g.Config)
	if err == nil && plan.ConfigHash != g.ConfigHash {
		err = invalid("INDEXING_MODEL_CHANGED", "Indexing dependencies changed.")
	}
	return instance, plan, err
}
func (instance stockInstance) open() (*sql.DB, error) {
	if instance.pg != nil {
		return stdlib.OpenDB(*instance.pg), nil
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(instance.file), RawQuery: "mode=rw&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_txlock=immediate"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}
