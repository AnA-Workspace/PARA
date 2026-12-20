// Package admin serves PARA's operator endpoints. Its snapshot DTOs
// contain display data only; callers must not populate them with secrets.
package admin

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"net/netip"
	"reflect"
	"strings"
	"time"

	"para/internal/catalog"
	"para/internal/codexlogin"
	"para/internal/operator"
	"para/internal/quota"
)

// ProviderHealth describes observed routing health, independent of readiness.
type ProviderHealth uint8

const (
	HealthUnknown  ProviderHealth = iota
	HealthClosed                  // Circuit is closed; attempts may proceed.
	HealthOpen                    // Circuit is open; attempts are blocked.
	HealthHalfOpen                // Circuit allows a recovery probe.
)

// Provider identifies a provider by its public catalog ID.
type Provider struct {
	ID     string
	Ready  bool
	Health ProviderHealth
}

// Model uses public catalog IDs only.
type Model struct {
	ID         string
	ProviderID string
	Ready      bool
}

// Quota describes a shared quota group, identified by its non-secret catalog ID.
type Quota struct {
	Group string
	quota.Snapshot
}

// Counters are cumulative gateway counters for the current process.
type Counters struct {
	Requests, Succeeded, Failed, UpstreamAttempts uint64
}

// Snapshot holds a sanitized dashboard view. A nil Counters value means the
// source does not supply counters, rather than implying zero traffic.
type Snapshot struct {
	Providers []Provider
	Models    []Model
	Quotas    []Quota
	Counters  *Counters
}

// SnapshotSource returns a read-only view safe for concurrent requests. Use
// configured public IDs, never raw requests, credentials, or upstream errors.
type SnapshotSource interface {
	Snapshot(context.Context) (Snapshot, error)
}

// SnapshotFunc adapts a function to SnapshotSource.
type SnapshotFunc func(context.Context) (Snapshot, error)

func (f SnapshotFunc) Snapshot(ctx context.Context) (Snapshot, error) { return f(ctx) }

// Options supplies the operator credential and optional probes and branding.
type Options struct {
	// Key protects metrics only. Empty disables metrics.
	Key string
	// LocalOnly enables legacy loopback-host access to metrics without Basic Auth.
	LocalOnly bool
	// Operator enables client key management and the free/auto strategy editor.
	Operator             *operator.Store
	DefaultStrategy      string
	Catalog              *catalog.Config
	ValidateHOJ          func(catalog.HOJSettings) error
	Codex                CodexOptions
	CodexLogin           LoginManager
	CredentialProviders  []catalog.CredentialProvider
	EffectiveCredentials map[string]string
	ValidateCredentials  func(map[string]string) error
	// Source supplies the dashboard and metrics; nil is an empty snapshot.
	Source SnapshotSource
	// Health optionally checks local service dependencies without calling providers.
	// A nil probe reports process liveness only. Errors are never exposed.
	Health func(context.Context) error
	// LogoSVG is the trusted static assets/para-logo.svg content, if supplied.
	LogoSVG []byte
}

type LoginManager interface {
	Snapshot() codexlogin.Status
	Status(context.Context) (codexlogin.Status, error)
	Start(context.Context, string) (codexlogin.Challenge, error)
	Cancel(context.Context) error
	Logout(context.Context) error
}

func hasLoginManager(m LoginManager) bool {
	if m == nil {
		return false
	}
	v := reflect.ValueOf(m)
	return (v.Kind() != reflect.Ptr && v.Kind() != reflect.Interface) || !v.IsNil()
}

const username = "admin"

//go:embed dashboard.html
var dashboardHTML string

//go:embed dashboard.css
var dashboardCSS string

var dashboard = template.Must(template.New("dashboard").Funcs(template.FuncMap{
	"ready": func(ready bool) string {
		if ready {
			return "준비됨"
		}
		return "사용 불가"
	},
	"health": func(state ProviderHealth) string {
		switch state {
		case HealthClosed:
			return "요청 허용"
		case HealthOpen:
			return "요청 차단"
		case HealthHalfOpen:
			return "복구 확인 중"
		default:
			return "확인 전"
		}
	},
	"limit": func(n int) string {
		if n <= 0 {
			return "미설정"
		}
		return fmt.Sprint(n)
	},
	"utc": func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05 UTC") },
}).Parse(dashboardHTML))

// New returns an exact-path handler for the /admin routes, /metrics, and /healthz.
// Administration and health are public. Metrics retains its separate access policy.
func New(opts Options) http.Handler {
	keyHash := sha256.Sum256([]byte(opts.Key))
	userHash := sha256.Sum256([]byte(username))
	var logo template.URL
	if len(opts.LogoSVG) != 0 {
		logo = template.URL("data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString(opts.LogoSVG))
	}
	// The CSS is a trusted, embedded file. The hash authorizes only this style block.
	styleHash := sha256.Sum256([]byte(dashboardCSS))
	csp := "default-src 'none'; style-src 'sha256-" + base64.StdEncoding.EncodeToString(styleHash[:]) +
		"'; img-src data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
	source, health := opts.Source, opts.Health
	csrf := http.NewCrossOriginProtection()

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", csp)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		// no-referrer makes Chromium serialize public HTTP form origins as null.
		// same-origin preserves CSRF provenance without leaking referrers off-site.
		w.Header().Set("Referrer-Policy", "same-origin")
		switch r.URL.Path {
		case "/healthz":
			if !checkGET(w, r) {
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			if health != nil && health(r.Context()) != nil {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			fmt.Fprintln(w, "ok")
		case "/admin/credentials", "/admin/hoj", "/admin/codex", "/admin/codex-login", "/admin/codex-login/status", "/admin", "/admin/", "/metrics", "/admin/strategy", "/admin/keys/issue", "/admin/keys/revoke":
			if r.URL.Path == "/metrics" {
				if opts.LocalOnly {
					if !LoopbackHost(r.Host) {
						http.Error(w, "루프백 주소로 접속하세요.", http.StatusForbidden)
						return
					}
				} else if opts.Key == "" {
					http.NotFound(w, r)
					return
				} else {
					user, key, ok := r.BasicAuth()
					gotUser := sha256.Sum256([]byte(user))
					gotKey := sha256.Sum256([]byte(key))
					match := subtle.ConstantTimeCompare(gotUser[:], userHash[:]) & subtle.ConstantTimeCompare(gotKey[:], keyHash[:])
					if !ok || match != 1 {
						w.Header().Set("WWW-Authenticate", `Basic realm="PARA admin", charset="UTF-8"`)
						http.Error(w, "인증이 필요합니다.", http.StatusUnauthorized)
						return
					}
				}
			}
			if r.URL.Path == "/admin/codex-login/status" {
				if !checkGET(w, r) {
					return
				}
				if opts.Operator == nil {
					http.NotFound(w, r)
					return
				}
				if !hasLoginManager(opts.CodexLogin) {
					http.Error(w, "Codex login runtime is not configured.", http.StatusServiceUnavailable)
					return
				}
				status, err := opts.CodexLogin.Status(r.Context())
				if err != nil {
					http.Error(w, "Codex login status unavailable.", http.StatusServiceUnavailable)
					return
				}
				page, err := loadControls(r, opts)
				if err != nil {
					http.Error(w, "Codex login status unavailable.", http.StatusServiceUnavailable)
					return
				}
				page.Codex.Login = status
				render(w, "dashboard", dashboardPage{Controls: page, Logo: logo, CSS: template.CSS(dashboardCSS)})
				return
			}
			if r.URL.Path == "/admin/credentials" || r.URL.Path == "/admin/hoj" || r.URL.Path == "/admin/codex" || r.URL.Path == "/admin/codex-login" || r.URL.Path == "/admin/strategy" || r.URL.Path == "/admin/keys/issue" || r.URL.Path == "/admin/keys/revoke" {
				if opts.Operator == nil || (r.URL.Path == "/admin/hoj" && opts.ValidateHOJ == nil) {
					http.NotFound(w, r)
					return
				}
				writeOperator(w, r, csrf, opts)
				return
			}
			if !checkGET(w, r) {
				return
			}
			var data Snapshot
			if source != nil {
				var err error
				data, err = source.Snapshot(r.Context())
				if err != nil {
					http.Error(w, "상태를 조회할 수 없습니다.", http.StatusServiceUnavailable)
					return
				}
			}
			if r.URL.Path == "/metrics" {
				writeMetrics(w, data)
				return
			}
			page := dashboardPage{Snapshot: data, Logo: logo, CSS: template.CSS(dashboardCSS)}
			if opts.Operator != nil {
				settings, err := loadControls(r, opts)
				if err != nil {
					http.Error(w, "관리 설정을 조회할 수 없습니다.", http.StatusServiceUnavailable)
					return
				}
				page.Controls = settings
			}
			render(w, "dashboard", page)
		default:
			http.NotFound(w, r)
		}
	})
}

type dashboardPage struct {
	Snapshot
	Logo             template.URL
	CSS              template.CSS
	Controls         *controls
	CodexLoginStatus codexlogin.Status
}

func render(w http.ResponseWriter, name string, data any) {
	var page strings.Builder
	if err := dashboard.ExecuteTemplate(&page, name, data); err != nil {
		http.Error(w, "관리 화면을 표시할 수 없습니다.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, page.String())
}

// LoopbackHost checks the HTTP Host without consulting proxy-supplied headers.
func LoopbackHost(host string) bool {
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	addr, err := netip.ParseAddr(host)
	return strings.EqualFold(host, "localhost") || (err == nil && addr.IsLoopback())
}

func checkGET(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet {
		return true
	}
	w.Header().Set("Allow", http.MethodGet)
	http.Error(w, "GET 요청만 허용됩니다.", http.StatusMethodNotAllowed)
	return false
}

func writeMetrics(w http.ResponseWriter, data Snapshot) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	// Keep labels out of this endpoint: it needs only aggregate numeric values.
	fmt.Fprintf(w, "# TYPE para_providers gauge\npara_providers %d\n", len(data.Providers))
	fmt.Fprintf(w, "# TYPE para_models gauge\npara_models %d\n", len(data.Models))
	if c := data.Counters; c != nil {
		fmt.Fprintf(w, "# TYPE para_requests_total counter\npara_requests_total %d\n", c.Requests)
		fmt.Fprintf(w, "# TYPE para_requests_succeeded_total counter\npara_requests_succeeded_total %d\n", c.Succeeded)
		fmt.Fprintf(w, "# TYPE para_requests_failed_total counter\npara_requests_failed_total %d\n", c.Failed)
		fmt.Fprintf(w, "# TYPE para_upstream_attempts_total counter\npara_upstream_attempts_total %d\n", c.UpstreamAttempts)
	}
}
