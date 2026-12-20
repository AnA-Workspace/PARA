package admin

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"para/internal/codexlogin"
	"para/internal/operator"
	"para/internal/quota"
)

const testKey = "fixture-admin-key"

type loginMock struct {
	state string
	calls []string
}

const (
	testDeviceURL  = "https://example.test/device"
	testDeviceCode = "ONE-TIME"
	testBrowserURL = "https://example.test/browser?state=one-time"
)

func (m *loginMock) Snapshot() codexlogin.Status { return codexlogin.Status{State: m.state} }
func (m *loginMock) Status(context.Context) (codexlogin.Status, error) {
	m.calls = append(m.calls, "status")
	return m.Snapshot(), nil
}
func (m *loginMock) Start(_ context.Context, flow string) (codexlogin.Challenge, error) {
	m.calls = append(m.calls, flow)
	if m.state == "pending" {
		return codexlogin.Challenge{}, codexlogin.ErrBusy
	}
	m.state = "pending"
	challenge := codexlogin.Challenge{Type: flow, LoginID: "fixture-login-id"}
	if flow == "chatgptDeviceCode" {
		challenge.VerificationURL = testDeviceURL
		challenge.UserCode = testDeviceCode
	} else {
		challenge.AuthURL = testBrowserURL
	}
	return challenge, nil
}
func (m *loginMock) Cancel(context.Context) error {
	m.calls = append(m.calls, "cancel")
	m.state = "cancelled"
	return nil
}
func (m *loginMock) Logout(context.Context) error {
	m.calls = append(m.calls, "logout")
	m.state = "signed_out"
	return nil
}

func request(h http.Handler, method, path, user, key string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	if user != "" || key != "" {
		r.SetBasicAuth(user, key)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestProtectedEndpoints(t *testing.T) {
	for _, path := range []string{"/metrics"} {
		t.Run(path, func(t *testing.T) {
			calls := 0
			source := SnapshotFunc(func(context.Context) (Snapshot, error) {
				calls++
				return Snapshot{}, nil
			})
			for _, tc := range []struct {
				name, configuredKey, method, username, password string
				status                                          int
			}{
				{"disabled", "", "GET", "admin", testKey, 404},
				{"anonymous", testKey, "GET", "", "", 401},
				{"gateway key", testKey, "GET", "admin", "fixture-gateway-key", 401},
				{"wrong username", testKey, "GET", "operator", testKey, 401},
				{"unauthorized method", testKey, "POST", "", "", 401},
				{"post", testKey, "POST", "admin", testKey, 405},
				{"head", testKey, "HEAD", "admin", testKey, 405},
				{"valid", testKey, "GET", "admin", testKey, 200},
			} {
				t.Run(tc.name, func(t *testing.T) {
					h := New(Options{Key: tc.configuredKey, Source: source})
					w := request(h, tc.method, path, tc.username, tc.password)
					if w.Code != tc.status || (w.Header().Get("WWW-Authenticate") != "") != (tc.status == 401) {
						t.Fatalf("status %d, headers %v", w.Code, w.Header())
					}
					if tc.status == 405 && w.Header().Get("Allow") != "GET" {
						t.Fatalf("Allow = %q", w.Header().Get("Allow"))
					}
					if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
						t.Errorf("missing response headers: %v", w.Header())
					}
				})
			}
			if calls != 1 {
				t.Errorf("snapshot called %d times, want 1", calls)
			}
		})
	}
}

func TestDashboardAndMetrics(t *testing.T) {
	const untrustedID = `<script>alert("x")</script>`
	logo, err := os.ReadFile("../../assets/para-logo.svg")
	if err != nil {
		t.Fatal(err)
	}
	h := New(Options{Key: testKey, LogoSVG: logo, Source: SnapshotFunc(func(context.Context) (Snapshot, error) {
		return Snapshot{
			Providers: []Provider{{ID: untrustedID, Ready: true, Health: HealthHalfOpen}},
			Models:    []Model{{ID: "sample-model", ProviderID: untrustedID}},
			Quotas: []Quota{{Group: "shared", Snapshot: quota.Snapshot{
				Limits: quota.Limits{RPM: 10, RPD: 500}, RequestsMinute: 3, RequestsDay: 17, TokensMinute: 99,
				CooldownUntil: time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC),
			}}},
			Counters: &Counters{Requests: 16, Succeeded: 9, Failed: 7, UpstreamAttempts: 21},
		}, nil
	})})
	w := request(h, "GET", "/admin?secret=fixture-query-secret", "admin", testKey)
	if w.Code != 200 || w.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("status %d, headers %v", w.Code, w.Header())
	}
	body := w.Body.String()
	for _, text := range []string{"PARA 관리", "복구 확인 중", "사용 불가", "sample-model", "3 / 10", "17 / 500", "99 / 미설정", "2026-02-03 04:05:06 UTC", "<dd>21</dd>", "&lt;script&gt;"} {
		if !strings.Contains(body, text) {
			t.Errorf("dashboard missing %q", text)
		}
	}
	if !strings.Contains(html.UnescapeString(body), "data:image/svg+xml;base64,"+base64.StdEncoding.EncodeToString(logo)) {
		t.Error("dashboard did not embed the supplied logo")
	}
	if strings.Contains(body, "<script>") || strings.Contains(body, "fixture-query-secret") || strings.Contains(body, testKey) {
		t.Error("dashboard leaked unescaped HTML or credentials")
	}
	_, after, _ := strings.Cut(body, "<style>")
	style, _, _ := strings.Cut(after, "</style>")
	hash := sha256.Sum256([]byte(style))
	if style == "" || !strings.Contains(w.Header().Get("Content-Security-Policy"), "style-src 'sha256-"+base64.StdEncoding.EncodeToString(hash[:])+"'") {
		t.Error("CSP does not authorize the rendered stylesheet")
	}
	w = request(h, "GET", "/metrics", "admin", testKey)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "para_requests_total 16\n") || !strings.Contains(w.Body.String(), "para_upstream_attempts_total 21\n") {
		t.Fatalf("metrics response: %d %s", w.Code, w.Body)
	}
	for _, private := range []string{untrustedID, "sample-model", "shared", testKey} {
		if strings.Contains(w.Body.String(), private) {
			t.Error("metrics leaked an ID or credential")
		}
	}
}

func TestCodexLoginHTTPFormsAndOrigin(t *testing.T) {
	db, err := os.CreateTemp(t.TempDir(), "operator-*.db")
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	store, err := operator.Open(db.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	mock := &loginMock{state: "signed_out"}
	h := New(Options{Operator: store, CodexLogin: mock})
	const dashboardOrigin = "http://192.168.0.33:8180"
	const cancelButton = `name="action" value="cancel"`
	const deviceButton = `name="action" value="device"`
	const statusPath = "/admin/codex-login/status"
	post := func(action, origin string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", dashboardOrigin+"/admin/codex-login", strings.NewReader("action="+action))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	assertPage := func(w *httptest.ResponseRecorder, expected ...string) string {
		t.Helper()
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("status %d, headers %v", w.Code, w.Header())
		}
		body := w.Body.String()
		for _, text := range expected {
			if !strings.Contains(body, text) {
				t.Errorf("dashboard missing %q", text)
			}
		}
		return body
	}
	assertNoChallenge := func(body string) {
		t.Helper()
		for _, secret := range []string{testDeviceCode, testDeviceURL, testBrowserURL, "fixture-login-id"} {
			if strings.Contains(body, secret) {
				t.Errorf("dashboard exposed %q outside the start response", secret)
			}
		}
	}
	get := func(path string) *httptest.ResponseRecorder {
		return request(h, "GET", dashboardOrigin+path, "", "")
	}
	const browserButton = `name="action" value="browser"`
	const browserDetailsStart = "<details>\n      <summary>로컬 브라우저 로그인</summary>"
	body := assertPage(get("/admin/"), deviceButton, browserButton, browserDetailsStart)
	primary, details, _ := strings.Cut(body, browserDetailsStart)
	browserDetails, _, _ := strings.Cut(details, "</details>")
	if !strings.Contains(primary, deviceButton) || !strings.Contains(browserDetails, browserButton) {
		t.Error("device login should precede the collapsed browser option")
	}
	if w := post("device", "https://other.test"); w.Code != http.StatusForbidden {
		t.Fatalf("foreign start status %d", w.Code)
	}
	assertPage(post("device", dashboardOrigin), testDeviceCode, testDeviceURL, cancelButton, statusPath+"#codex")
	for _, path := range []string{"/admin/", statusPath} {
		body := assertPage(get(path), "<strong>pending</strong>", cancelButton, statusPath+"#codex")
		assertNoChallenge(body)
		if strings.Contains(body, deviceButton) {
			t.Errorf("%s offered a new login while pending", path)
		}
	}
	if w := post("cancel", "https://other.test"); w.Code != http.StatusForbidden {
		t.Fatalf("foreign cancel status %d", w.Code)
	}
	body = assertPage(post("cancel", dashboardOrigin), "<strong>cancelled</strong>", deviceButton)
	assertNoChallenge(body)
	if strings.Contains(body, cancelButton) {
		t.Error("dashboard offered cancellation after the attempt was cancelled")
	}
	assertPage(post("device", dashboardOrigin), testDeviceCode, testDeviceURL)
	assertPage(post("cancel", dashboardOrigin), deviceButton)
	assertPage(post("browser", dashboardOrigin), testBrowserURL, cancelButton)
	assertNoChallenge(assertPage(get(statusPath), "<strong>pending</strong>", cancelButton))
	assertNoChallenge(assertPage(post("logout", dashboardOrigin), "<strong>signed_out</strong>"))
	if strings.Join(mock.calls, ",") != "chatgptDeviceCode,status,cancel,chatgptDeviceCode,cancel,chatgpt,status,logout" {
		t.Fatalf("calls %v", mock.calls)
	}
}

func TestHealthAndSnapshotErrors(t *testing.T) {
	privateErr := errors.New("fixture-private-diagnostic")
	h := New(Options{
		Key:    testKey,
		Source: SnapshotFunc(func(context.Context) (Snapshot, error) { return Snapshot{}, privateErr }),
		Health: func(context.Context) error { return privateErr },
	})
	for _, path := range []string{"/admin", "/metrics", "/healthz"} {
		w := request(h, "GET", path, "admin", testKey)
		if w.Code != 503 || strings.Contains(w.Body.String(), privateErr.Error()) {
			t.Errorf("%s: status %d, body %s", path, w.Code, w.Body)
		}
	}
	if w := request(New(Options{}), "GET", "/healthz", "", ""); w.Code != 200 || w.Body.String() != "ok\n" || w.Header().Get("WWW-Authenticate") != "" {
		t.Errorf("health: status %d, body %s", w.Code, w.Body)
	}
	if w := request(h, "POST", "/healthz", "", ""); w.Code != 405 || w.Header().Get("Allow") != "GET" {
		t.Errorf("health method: status %d, headers %v", w.Code, w.Header())
	}
	if w := request(h, "GET", "/admin/extra", "admin", testKey); w.Code != 404 {
		t.Errorf("unknown path: status %d", w.Code)
	}
}

func TestEmptyDashboard(t *testing.T) {
	w := request(New(Options{Key: testKey}), "GET", "/admin", "admin", testKey)
	for _, text := range []string{"요청 집계가 연결되지 않았습니다", "표시할 공급자가 없습니다", "표시할 모델이 없습니다", "표시할 할당량 그룹이 없습니다"} {
		if w.Code != 200 || !strings.Contains(w.Body.String(), text) {
			t.Errorf("status %d, empty state missing %q", w.Code, text)
		}
	}
}

// Chromium on insecure non-loopback HTTP suppresses form Origin with
// no-referrer. Keep the policy that permits strict same-origin form writes.
func TestFormReferrerPolicy(t *testing.T) {
	w := request(New(Options{Key: testKey}), "GET", "/admin/", "admin", testKey)
	if got := w.Header().Get("Referrer-Policy"); got != "same-origin" {
		t.Fatalf("public HTTP forms need same-origin policy, got %q", got)
	}
}
