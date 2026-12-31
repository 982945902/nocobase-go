package distribution

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
)

const (
	runnerKeyHeader         = "X-Nocobase-Runner-Key"
	downloadTokenHeader     = "X-Nocobase-Download-Token"
	registrationTokenHeader = "X-Nocobase-Registration-Token"
	runTokenHeader          = "X-Nocobase-Run-Token"
	maxDownloads            = 3
)

type server struct {
	h       *host.Host
	assets  assetStore
	catalog func() (catalog, error)
	brand   branding
}

func Register(mux *http.ServeMux, h *host.Host) error {
	s := server{h: h, assets: assetsOf(h), catalog: loadCatalog(h), brand: loadBrand(h)}
	h.RunnerCLI = s.brand.product
	if !validChannel(s.assets.channel) {
		return agentError(apierror.InvalidArgument, "CONFIG_INVALID", "agents.dist.channel must be a directory name.")
	}
	for product, entry := range s.assets.npm {
		if !productName.MatchString(product) || !entry.valid() {
			return agentError(apierror.InvalidArgument, "CONFIG_INVALID", "agents.dist.npm requires a package name and an exact version for each product.")
		}
	}
	routes := map[string]func(http.ResponseWriter, *http.Request) error{
		"GET " + distPath + "/installScript":                                      s.install,
		"GET " + distPath + "/manifest":                                           s.manifest,
		"POST " + distPath + "/downloadTokens":                                    s.mint,
		"GET " + distPath + "/products/{product}/targets/{target}":                s.resolve,
		"GET " + distPath + "/products/{product}/versions/{version}/files/{file}": s.download,
		"GET /api/agents/cli/info":                                                s.cliInfo,
		"GET /api/agents/mcp/info":                                                s.mcpInfo,
		"GET /api/cli/manifest":                                                   s.cliManifest,
	}
	for _, section := range []string{"cli", "mcp"} {
		routes["GET /api/agents/"+section+"/settings"] = s.settings(section)
		routes["PATCH /api/agents/"+section+"/settings"] = s.settings(section)
	}
	for pattern, route := range routes {
		mux.Handle(pattern, apierror.HandlerFunc(route))
	}
	return nil
}

func agentError(status apierror.Status, reason, message string) error {
	return apierror.New(apierror.Options{Status: status, Reason: reason, Domain: "agents", Message: message})
}
func jsonData(w http.ResponseWriter, status int, data any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(struct {
		Data any `json:"data"`
	}{data})
}
func cliDisabled() error {
	return agentError(apierror.PermissionDenied, "CLI_DISABLED", "CLI access is disabled. Ask an administrator to enable it in System settings > AI > CLI.")
}
func forbidden(message string) error {
	return agentError(apierror.PermissionDenied, "FORBIDDEN", message)
}
func can(p *authorization.Permissions, r *http.Request, resource, action string) bool {
	return p.Can(r.Context(), authorization.ActionAccess(resource, action))
}

type distributionActor struct {
	id     string
	cliUse bool
	can    func(string, string) bool
}

func (s server) distributionActor(r *http.Request, onlineAllowed bool) (distributionActor, error) {
	var p *authorization.Permissions
	if onlineAllowed && hasOnlineToken(r) {
		identity, err := s.onlineIdentity(r, true)
		if err != nil {
			return distributionActor{}, err
		}
		p = identity.Permissions
	} else {
		runID, actor, actions, err := s.runIdentity(r)
		if err != nil {
			return distributionActor{}, err
		}
		if runID != "" {
			return distributionActor{actor.ID, slices.Contains(actions, "agents.cli/use"), func(resource, action string) bool { return slices.Contains(actions, resource+"/"+action) }}, nil
		}
		p, err = s.h.Permissions(r)
		if err != nil {
			return distributionActor{}, err
		}
	}
	return distributionActor{p.Principal().ID, can(p, r, "agents.cli", "use"), func(resource, action string) bool { return can(p, r, resource, action) }}, nil
}

func credentialHash(token string) string {
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:])
}
func timestamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func (s server) admit(r *http.Request, product, target string) (string, error) {
	ctx := r.Context()
	if key := r.Header.Get(runnerKeyHeader); key != "" {
		var status, revoked sql.NullString
		var inactive bool
		err := s.h.DB.QueryRowContext(ctx, `SELECT r.status, c.revoked_at,
			CASE WHEN r.owner_user_id IS NULL THEN FALSE ELSE u.id IS NULL OR u.disabled_at IS NOT NULL OR u.deleted_at IS NOT NULL END
			FROM ag_runner_credentials c LEFT JOIN ag_runners r ON r.id=c.runner_id
			LEFT JOIN "user" u ON u.id=r.owner_user_id WHERE c.key_hash=?`, credentialHash(key)).Scan(&status, &revoked, &inactive)
		if errors.Is(err, sql.ErrNoRows) {
			return "", agentError(apierror.Unauthenticated, "RUNNER_KEY_INVALID", "The runner key is not valid. Register the runner again.")
		}
		if err != nil {
			return "", err
		}
		// Downloads can recover an older runner and never refresh its heartbeat.
		if revoked.Valid || !status.Valid || status.String == "revoked" {
			return "", agentError(apierror.Unauthenticated, "RUNNER_REVOKED", "This runner was revoked. Register it again to use it.")
		}
		if inactive {
			return "", agentError(apierror.Unauthenticated, "RUNNER_OWNER_DISABLED", "This runner's owner can no longer sign in, so the runner cannot work until their account is enabled again.")
		}
		return "", nil
	}
	if token := r.Header.Get(downloadTokenHeader); token != "" {
		current, err := s.readSettings(r, "cli")
		if err != nil {
			return "", err
		}
		if !current.Enabled {
			return "", cliDisabled()
		}
		if product != "" && product != s.brand.product {
			return "", agentError(apierror.Unauthenticated, "DOWNLOAD_TOKEN_INVALID", "A download token downloads only "+s.brand.product+".")
		}
		hash := credentialHash(token)
		return hash, s.admitToken(r, hash, target, false)
	}
	if token := r.Header.Get(registrationTokenHeader); token != "" {
		var id string
		err := s.h.DB.QueryRowContext(ctx, `SELECT id FROM ag_registration_tokens WHERE token_hash=? AND used_at IS NULL AND expires_at>?`, credentialHash(token), database.UTCDateTime(timestamp(time.Now()))).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			err = agentError(apierror.Unauthenticated, "REGISTRATION_TOKEN_INVALID", `The registration token is unknown, used or expired. Create a new one with "Add runtime".`)
		}
		return "", err
	}
	actor, err := s.distributionActor(r, false)
	if err != nil {
		return "", err
	}
	if actor.can("agents.runners", "manage") {
		return "", nil
	}
	if !actor.cliUse {
		return "", forbidden("This needs agents.cli use permission.")
	}
	current, err := s.readSettings(r, "cli")
	if err != nil {
		return "", err
	}
	if !current.Enabled {
		return "", cliDisabled()
	}
	return "", nil
}

func (s server) admitToken(r *http.Request, hash, target string, download bool) error {
	ctx := r.Context()
	now := database.UTCDateTime(timestamp(time.Now()))
	var saved sql.NullString
	query := `SELECT target FROM ag_download_tokens WHERE token_hash=? AND expires_at>? AND downloads<?`
	var err error
	if target == "" && !download {
		err = s.h.DB.QueryRowContext(ctx, query, hash, now, maxDownloads).Scan(&saved)
	} else {
		// Serialize platform binding and counting against other uses of this token.
		tx, beginErr := s.h.DB.BeginTx(ctx, nil)
		if beginErr != nil {
			return beginErr
		}
		defer tx.Rollback()
		if _, err = tx.ExecContext(ctx, `UPDATE ag_download_tokens SET downloads=downloads WHERE token_hash=?`, hash); err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, query, hash, now, maxDownloads).Scan(&saved)
		if err == nil && (target == "" || !saved.Valid || saved.String == target) {
			increment := 0
			if download {
				increment = 1
			}
			if _, err = tx.ExecContext(ctx, `UPDATE ag_download_tokens SET target=COALESCE(target,NULLIF(?,'')),downloads=downloads+? WHERE token_hash=?`, target, increment, hash); err != nil {
				return err
			}
			return tx.Commit()
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return agentError(apierror.Unauthenticated, "DOWNLOAD_TOKEN_INVALID", "The download token is unknown, expired or used up. Get a new one where you copied it.")
	}
	if err != nil {
		return err
	}
	if target != "" && saved.Valid && saved.String != target {
		return agentError(apierror.Unauthenticated, "DOWNLOAD_TOKEN_INVALID", "This download token is for "+saved.String+", not "+target+".")
	}
	return nil
}

func (s server) mint(w http.ResponseWriter, r *http.Request) error {
	actor, err := s.distributionActor(r, true)
	if err != nil {
		return err
	}
	if !actor.cliUse {
		return forbidden("This needs agents.cli use permission.")
	}
	current, err := s.readSettings(r, "cli")
	if err != nil {
		return err
	}
	if !current.Enabled {
		return cliDisabled()
	}
	var id string
	if s.h.GenerateID == nil {
		id = uuid.NewString()
	} else {
		id, err = s.h.GenerateID()
		if err != nil {
			return err
		}
	}
	var bytes [32]byte
	if _, err = rand.Read(bytes[:]); err != nil {
		return err
	}
	token := "fgdl_" + base64.RawURLEncoding.EncodeToString(bytes[:])
	now := time.Now()
	expiration := timestamp(now.Add(30 * time.Minute))
	_, err = s.h.DB.ExecContext(r.Context(), `INSERT INTO ag_download_tokens(id,token_hash,created_by_id,downloads,expires_at,created_at) VALUES(?,?,NULLIF(?,''),0,?,?)`, id, credentialHash(token), actor.id, database.UTCDateTime(expiration), database.UTCDateTime(timestamp(now)))
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	return jsonData(w, http.StatusCreated, map[string]any{"token": token, "expiresAt": expiration, "maxDownloads": maxDownloads})
}

func (s server) manifest(w http.ResponseWriter, r *http.Request) error {
	if _, err := s.admit(r, "", ""); err != nil {
		return err
	}
	return jsonData(w, http.StatusOK, s.assets.manifest())
}
func (s server) resolve(w http.ResponseWriter, r *http.Request) error {
	product, target := r.PathValue("product"), r.PathValue("target")
	if _, err := s.admit(r, product, target); err != nil {
		return err
	}
	query := r.URL.Query()
	format, accept := query.Get("format"), query.Get("accept")
	if err := validateRouteValues(map[string]string{"product": product, "target": target, "accept": accept}); err != nil {
		return err
	}
	if query.Has("format") && format != "json" && format != "env" {
		return fieldError("format", "Expected json or env.")
	}
	supported := slices.ContainsFunc(strings.Split(accept, ","), func(v string) bool { return strings.TrimSpace(v) == "npm" })
	found, err := s.assets.resolve(product, target, supported)
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	if format == "env" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, err = io.WriteString(w, found.env())
		return err
	}
	return jsonData(w, http.StatusOK, found)
}
func (s server) download(w http.ResponseWriter, r *http.Request) error {
	product, version, name := r.PathValue("product"), r.PathValue("version"), r.PathValue("file")
	hash, err := s.admit(r, product, "")
	if err != nil {
		return err
	}
	if err := validateRouteValues(map[string]string{"product": product, "version": version, "file": name}); err != nil {
		return err
	}
	file, asset, target, err := s.assets.open(product, version, name)
	if err != nil {
		return err
	}
	defer file.Close()
	if hash != "" && r.Method == http.MethodGet {
		if target == "universal" {
			target = ""
		}
		if err := s.admitToken(r, hash, target, true); err != nil {
			return err
		}
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Length", strconv.FormatInt(asset.Size, 10))
	w.Header().Set("X-Checksum-SHA256", asset.SHA256)
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, file)
	}
	return nil
}

func validateRouteValues(fields map[string]string) error {
	for key, value := range fields {
		if len(value) > 200 {
			return fieldError(key, "Expected at most 200 characters.")
		}
	}
	return nil
}
func fieldError(field, message string) error {
	return apierror.InvalidInput([]apierror.InputIssue{{Path: []any{field}, Message: message}})
}

var serverURL = regexp.MustCompile(`^https?://[A-Za-z0-9.:\[\]_\-]+(?:/[A-Za-z0-9._~/\-]*)?$`)

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }
func (s server) install(w http.ResponseWriter, r *http.Request) error {
	current, err := s.readSettings(r, "cli")
	if err != nil {
		return err
	}
	brand := s.liveBrand(current)
	file := "agents-install.sh"
	if !current.Enabled {
		file = "agents-install-runner.sh"
	}
	body, err := os.ReadFile(filepath.Join(s.h.Config.Paths.Code, file))
	if err != nil {
		return packageUnavailable(err)
	}
	server := strings.TrimRight(s.h.Config.App.PublicOrigin, "/")
	if server == "" {
		proto := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])
		if proto != "http" && proto != "https" {
			proto = "http"
			if r.TLS != nil {
				proto = "https"
			}
		}
		hostname := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0])
		if hostname == "" {
			hostname = r.Host
		}
		server = proto + "://" + hostname
	}
	server += s.base()
	if !serverURL.MatchString(server) {
		server = ""
	}
	script := strings.NewReplacer("go-template-cli", brand.Bin, "go-template-product", brand.product, "'GO_TEMPLATE_DISPLAY'", shellQuote(brand.DisplayName), "'GO_TEMPLATE_PREFIX'", shellQuote(brand.EnvPrefix), "http://go-template.invalid", server).Replace(string(body))
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	_, err = io.WriteString(w, script)
	return err
}
func (s server) base() string { return strings.TrimRight(s.h.Config.App.PublicBasePath, "/") }
