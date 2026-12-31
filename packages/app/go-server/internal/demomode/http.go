package demomode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strings"

	"golang.org/x/text/language"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/locales"
)

var (
	sessionListing = regexp.MustCompile(`(?i)/auth/+list-sessions/*$`)
	strictPath     = regexp.MustCompile(`(?i)/(?:revoke-?(?:other-?)?sessions?|update-?session|auth/+api-key/+create|(?:system)?apiKeys(?:/[^/]+/rotate)?)/*$`)
)

func Register(mux *http.ServeMux, h *host.Host) error {
	s, err := New(h.Config)
	if err != nil {
		return err
	}
	return s.Register(mux, h)
}

// Register exposes routes for the explicitly installed plugin, even when its mode is off.
func (s *Service) Register(mux *http.ServeMux, h *host.Host) error {
	if mux == nil || h == nil {
		return fmt.Errorf("demo mode requires a router and a plugin host")
	}
	if s.Enabled() && h.Authz != nil && h.Permissions != nil {
		if err := registerAccess(h.Authz); err != nil {
			return err
		}
	}
	mux.HandleFunc("GET /api/demoMode/status", func(w http.ResponseWriter, r *http.Request) {
		writeData(w, map[string]bool{"enabled": s.Enabled()})
	})
	s.registerConfiguration(mux, h)
	s.registerAccounts(mux, h)
	s.registerModel(mux)
	s.registerData(mux, h)
	return nil
}

func registerAccess(authz *authorization.Service) error {
	text := func(key string) authorization.Label {
		return authorization.Label{Namespace: PackageName, Key: "authorization." + key}
	}
	for _, resource := range []struct {
		id, title, manage string
		highRisk          bool
	}{
		{configurationResource, "configuration", "configure", false},
		{dataResource, "title", "manage", true},
	} {
		for _, name := range []string{"read", "manage"} {
			options := authorization.ActionOptions{Surface: "settings", ResourceTitle: text(resource.title), Title: text(name), CredentialAllowed: true}
			legacy := name
			if name == "manage" {
				legacy = resource.manage
				options.Title = text(resource.manage)
				options.Requires = []string{"read"}
				options.HighRisk = resource.highRisk
				options.Sensitive = !resource.highRisk
			}
			options.Aliases = []authorization.Check{{Resource: authorization.Resource{Type: "settings", ID: resource.id}, Action: legacy}}
			if err := authz.Register(authorization.ActionAccess(resource.id, name), options); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeData(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"data": value})
}

// Wrap attaches a request-scoped guard to all routes, including reads and upgrades.
// Install outside the handlers that render errors so their failed responses can be replaced.
func (s *Service) Wrap(next http.Handler) http.Handler {
	if !s.Enabled() {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if sessionListing.MatchString(path) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "Session listing is disabled in Demo Mode."})
			return
		}
		if s.db == nil {
			apierror.Write(w, r, fmt.Errorf("demo mode database has not been probed"))
			return
		}
		allowed, err := s.requestTables(r.Context())
		if err != nil {
			apierror.Write(w, r, err)
			return
		}
		state := &requestState{owner: s, strict: strictPath.MatchString(path), allowed: allowed}
		defer state.ended.Store(true)
		r = r.WithContext(context.WithValue(r.Context(), requestKey{}, state))
		writer := &guardWriter{ResponseWriter: w}
		next.ServeHTTP(writer, r)
		state.ended.Store(true)
		if state.blocked.Load() {
			slog.Info("Demo mode refused a write", "method", r.Method, "path", path, "status", writer.status)
			if writer.status >= http.StatusBadRequest && !writer.committed {
				s.respondReadOnly(w, r)
				return
			}
		}
		writer.finish()
	})
}

type guardWriter struct {
	http.ResponseWriter
	body      bytes.Buffer
	status    int
	committed bool
}

func (w *guardWriter) WriteHeader(status int) {
	if w.status != 0 || w.committed {
		return
	}
	if status >= 100 && status < 200 && status != http.StatusSwitchingProtocols {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	w.status = status
	if status < http.StatusBadRequest {
		w.finish()
	}
}

func (w *guardWriter) Write(body []byte) (int, error) {
	if w.status == 0 && !w.committed {
		w.WriteHeader(http.StatusOK)
	}
	if w.committed {
		return w.ResponseWriter.Write(body)
	}
	return w.body.Write(body)
}

func (w *guardWriter) finish() {
	if w.committed || w.status == 0 {
		return
	}
	w.committed = true
	w.ResponseWriter.WriteHeader(w.status)
	if w.body.Len() != 0 {
		_, _ = w.body.WriteTo(w.ResponseWriter)
	}
}

func (w *guardWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *guardWriter) FlushError() error {
	if w.status >= http.StatusBadRequest && !w.committed {
		return nil
	}
	w.WriteHeader(http.StatusOK)
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *guardWriter) Flush() { _ = w.FlushError() }

func (w *guardWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, buf, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.committed = true
	}
	return conn, buf, err
}

var translationLocales = []string{"en-US", "de-DE", "es-ES", "fr-FR", "id-ID", "ja-JP", "ko-KR", "pt-BR", "ru-RU", "vi-VN", "zh-CN", "zh-TW"}
var translations = []string{
	readOnlyMessage,
	"Dies ist eine Demo. Änderungen können nicht gespeichert werden.",
	"Esta es una demostración. No se pueden guardar cambios.",
	"Ceci est une démonstration. Les modifications ne peuvent pas être enregistrées.",
	"Ini adalah demo. Perubahan tidak dapat disimpan.",
	"デモ環境のため、変更は保存できません。",
	"데모 환경에서는 변경 사항을 저장할 수 없습니다.",
	"Esta é uma demonstração. As alterações não podem ser salvas.",
	"Это демоверсия, изменения не сохраняются.",
	"Đây là bản demo. Không thể lưu thay đổi.",
	"演示模式不能修改",
	"示範模式無法儲存變更。",
}
var translationMatcher = func() language.Matcher {
	tags := make([]language.Tag, 0, len(translationLocales))
	for _, locale := range translationLocales {
		tags = append(tags, language.MustParse(locale))
	}
	return language.NewMatcher(tags)
}()

func (s *Service) respondReadOnly(w http.ResponseWriter, r *http.Request) {
	_, index := language.MatchStrings(translationMatcher, locales.Preference(r), s.locale)
	w.Header().Add("Server-Timing", "demo-read-only")
	if id := w.Header().Get(apierror.RequestIDHeader); id != "" {
		r = r.Clone(r.Context())
		r.Header.Set(apierror.RequestIDHeader, id)
	}
	apierror.Write(w, r, apierror.New(apierror.Options{
		Status: apierror.FailedPrecondition, Reason: "DEMO_READ_ONLY", Domain: "demoMode", Message: readOnlyMessage,
		LocalizedMessage: &apierror.LocalizedMessage{Locale: translationLocales[index], Message: translations[index]},
	}))
}

// EffectException permits a matching method and route to proceed to normal authorization.
type EffectException struct{ Method, Path string }

var (
	effectParam  = regexp.MustCompile(`^:[A-Za-z_][A-Za-z0-9_]*$`)
	effectMethod = regexp.MustCompile(`^[A-Za-z]+$`)
)

// EffectsGuard refuses configured non-read paths before their handlers produce external effects.
func (s *Service) EffectsGuard(paths []string, allow []EffectException) (func(http.Handler) http.Handler, error) {
	protected := make([]*regexp.Regexp, 0, len(paths))
	for _, path := range paths {
		pattern, err := compileEffectPath(path)
		if err != nil {
			return nil, err
		}
		protected = append(protected, pattern)
	}
	exceptions := make(map[string][]*regexp.Regexp)
	for _, rule := range allow {
		if !effectMethod.MatchString(rule.Method) {
			return nil, fmt.Errorf("invalid demo effects guard method: %s", rule.Method)
		}
		pattern, err := compileEffectPath(rule.Path)
		if err != nil {
			return nil, err
		}
		method := strings.ToUpper(rule.Method)
		exceptions[method] = append(exceptions[method], pattern)
	}
	matches := func(patterns []*regexp.Regexp, path string) bool {
		for _, pattern := range patterns {
			if pattern.MatchString(path) {
				return true
			}
		}
		return false
	}
	return func(next http.Handler) http.Handler {
		if !s.Enabled() {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path := r.URL.Path
			if strings.HasPrefix(path, s.basePath+"/") {
				path = strings.TrimPrefix(path, s.basePath)
			}
			switch r.Method {
			case http.MethodGet, http.MethodHead, http.MethodOptions:
			default:
				if matches(protected, path) && !matches(exceptions[r.Method], path) {
					s.respondReadOnly(w, r)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}, nil
}

func compileEffectPath(path string) (*regexp.Regexp, error) {
	if !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "?#") {
		return nil, fmt.Errorf("invalid demo effects guard path: %s", path)
	}
	var source strings.Builder
	source.WriteString("(?s)^")
	segments := strings.Split(path[1:], "/")
	for index, segment := range segments {
		switch {
		case segment == "*" && index == len(segments)-1:
			source.WriteString("(?:/.*)?")
		case effectParam.MatchString(segment):
			source.WriteString("/[^/]+")
		case strings.ContainsAny(segment, "*:") || segment == "" && path != "/":
			return nil, fmt.Errorf("invalid demo effects guard path: %s", path)
		default:
			source.WriteByte('/')
			source.WriteString(regexp.QuoteMeta(segment))
		}
	}
	source.WriteString("/?$")
	return regexp.Compile(source.String())
}
