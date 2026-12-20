package admin

import (
	"errors"
	"html/template"
	"mime"
	"net"
	"net/http"

	"para/internal/codexlogin"
	"para/internal/operator"
)

type controls struct {
	Credentials      []credentialStatus
	Codex            codexStatus
	HOJ              *hojStatus
	Current, Default string
	Strategies       []string
	Keys             []operator.Key
}

type CodexOptions struct {
	Listen                           string
	ExplicitLoopback, DisabledByFlag bool
}

type codexStatus struct {
	CodexOptions
	Enabled, Saved, Effective bool
	Endpoint, ExampleEndpoint string
	Login                     codexlogin.Status
	Challenge                 codexlogin.Challenge
}

func loadControls(r *http.Request, opts Options) (*controls, error) {
	ctx, store := r.Context(), opts.Operator
	current, err := store.Strategy(ctx)
	if err != nil {
		return nil, err
	}
	if current == "" {
		current = opts.DefaultStrategy
	}
	keys, err := store.ListKeys(ctx)
	if err != nil {
		return nil, err
	}
	enabled, saved, err := store.CodexPreference(ctx)
	if err != nil {
		return nil, err
	}
	codex := codexStatus{
		CodexOptions: opts.Codex, Enabled: enabled, Saved: saved,
		Effective:       enabled && opts.Codex.ExplicitLoopback && !opts.Codex.DisabledByFlag,
		ExampleEndpoint: "http://127.0.0.1:8080/codex",
	}
	if codex.ExplicitLoopback {
		listen := codex.Listen
		if host, port, _ := net.SplitHostPort(listen); port == "0" {
			if addr, ok := ctx.Value(http.LocalAddrContextKey).(net.Addr); ok {
				if _, port, err := net.SplitHostPort(addr.String()); err == nil {
					listen = net.JoinHostPort(host, port)
				}
			}
		}
		codex.ExampleEndpoint = "http://" + listen + "/codex"
		if codex.Effective {
			codex.Endpoint = codex.ExampleEndpoint
		}
	}
	settings := &controls{Codex: codex, Current: current, Default: opts.DefaultStrategy, Strategies: operator.Strategies(), Keys: keys}
	if hasLoginManager(opts.CodexLogin) {
		settings.Codex.Login = opts.CodexLogin.Snapshot()
	}
	if opts.Catalog != nil && opts.ValidateHOJ != nil {
		settings.HOJ, err = loadHOJ(ctx, opts.Catalog, store)
	}
	if err == nil {
		settings.Credentials, err = credentialStatuses(r, opts)
	}
	return settings, err
}

func writeOperator(w http.ResponseWriter, r *http.Request, csrf *http.CrossOriginProtection, opts Options) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST 요청만 허용됩니다.", http.StatusMethodNotAllowed)
		return
	}
	// Browser forms provide Origin or same-origin Fetch Metadata. Reject missing
	// signals too; these write routes are intended for the dashboard, not an API.
	if !sameOrigin(r, csrf) {
		http.Error(w, "관리 화면에서 요청을 다시 보내세요.", http.StatusForbidden)
		return
	}
	if mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mediaType != "application/x-www-form-urlencoded" {
		http.Error(w, "관리 화면의 폼을 사용하세요.", http.StatusUnsupportedMediaType)
		return
	}
	var maxBytes int64 = 1024
	if r.URL.Path == "/admin/hoj" {
		maxBytes = 256 << 10
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	if err := r.ParseForm(); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "요청 본문이 너무 큽니다.", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "입력 형식이 올바르지 않습니다.", http.StatusBadRequest)
		return
	}

	ctx, store := r.Context(), opts.Operator
	var err error
	switch r.URL.Path {
	case "/admin/codex-login":
		if !hasLoginManager(opts.CodexLogin) {
			http.Error(w, "Codex login runtime is not configured.", http.StatusServiceUnavailable)
			return
		}
		action := r.PostForm.Get("action")
		if len(r.PostForm) != 1 {
			http.Error(w, "Invalid Codex login form", 400)
			return
		}
		var challenge codexlogin.Challenge
		switch action {
		case "browser", "device":
			flow := "chatgpt"
			if action == "device" {
				flow = "chatgptDeviceCode"
			}
			challenge, err = opts.CodexLogin.Start(ctx, flow)
		case "cancel":
			err = opts.CodexLogin.Cancel(ctx)
		case "logout":
			err = opts.CodexLogin.Logout(ctx)
		default:
			http.Error(w, "Invalid action", 400)
			return
		}
		if err != nil {
			http.Error(w, "Codex login action failed; check the configured official runtime.", http.StatusServiceUnavailable)
			return
		}
		settings, loadErr := loadControls(r, opts)
		if loadErr != nil {
			http.Error(w, "Codex login status unavailable.", 503)
			return
		}
		settings.Codex.Challenge = challenge
		page := dashboardPage{Controls: settings, CSS: template.CSS(dashboardCSS)}
		render(w, "dashboard", page)
		return
	case "/admin/credentials":
		id, action, secret := r.PostForm.Get("provider"), r.PostForm.Get("action"), r.PostForm.Get("secret")
		allowed := false
		for _, p := range opts.CredentialProviders {
			if p.ID == id {
				allowed = true
			}
		}
		if !allowed || len(r.PostForm["provider"]) != 1 || len(r.PostForm["action"]) != 1 || len(r.PostForm["secret"]) > 1 || len(r.PostForm) > 3 {
			http.Error(w, "Invalid credential form", http.StatusBadRequest)
			return
		}
		values, loadErr := store.Credentials(ctx)
		if loadErr != nil {
			http.Error(w, "Credential unavailable", 503)
			return
		}
		switch action {
		case "reset":
			delete(values, id)
		case "delete":
			values[id] = ""
		case "save":
			values[id] = secret
		default:
			http.Error(w, "Invalid action", 400)
			return
		}
		if opts.ValidateCredentials != nil && opts.ValidateCredentials(values) != nil {
			http.Error(w, "Invalid or reused credential", 400)
			return
		}
		err = store.SetCredential(ctx, id, action, secret)
		if err != nil {
			http.Error(w, "Credential could not be saved", http.StatusBadRequest)
			return
		}
	case "/admin/codex":
		enabled, ok := formBool(r.PostForm["enabled"])
		if !ok || len(r.PostForm) != 1 || r.URL.Query().Has("enabled") {
			http.Error(w, "Codex 활성화 또는 비활성화 중 하나를 선택하세요.", http.StatusBadRequest)
			return
		}
		err = store.SetCodexEnabled(ctx, enabled)
	case "/admin/hoj":
		settings, validationErr := parseHOJForm(r.PostForm, opts.ValidateHOJ)
		if validationErr != nil {
			http.Error(w, validationErr.Error(), http.StatusBadRequest)
			return
		}
		err = store.SetHOJ(ctx, settings)
	case "/admin/strategy":
		err = store.SetStrategy(ctx, r.PostForm.Get("strategy"))
	case "/admin/keys/revoke":
		err = store.RevokeKey(ctx, r.PostForm.Get("id"))
	case "/admin/keys/issue":
		var key operator.Key
		var secret string
		key, secret, err = store.IssueKey(ctx, r.PostForm.Get("label"))
		if err == nil {
			render(w, "issued", struct {
				CSS   template.CSS
				Label string
				Key   string
			}{template.CSS(dashboardCSS), key.Label, secret})
			return
		}
	}
	switch {
	case err == nil:
		http.Redirect(w, r, "/admin/", http.StatusSeeOther)
	case errors.Is(err, operator.ErrInvalidStrategy):
		http.Error(w, "지원되는 전략을 선택하세요.", http.StatusBadRequest)
	case errors.Is(err, operator.ErrInvalidLabel):
		http.Error(w, "제어 문자 없이 128바이트 이내의 이름을 입력하세요.", http.StatusBadRequest)
	case errors.Is(err, operator.ErrInvalidKeyID):
		http.Error(w, "키 ID가 올바르지 않습니다.", http.StatusBadRequest)
	case errors.Is(err, operator.ErrKeyNotFound):
		http.Error(w, "활성 키를 찾을 수 없습니다.", http.StatusNotFound)
	default:
		http.Error(w, "관리 설정을 저장할 수 없습니다.", http.StatusServiceUnavailable)
	}
}

func sameOrigin(r *http.Request, csrf *http.CrossOriginProtection) bool {
	if csrf.Check(r) != nil {
		return false
	}
	if r.Header.Get("Sec-Fetch-Site") == "same-origin" {
		return true
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return r.Header.Get("Origin") == scheme+"://"+r.Host
}

func formBool(values []string) (value, valid bool) {
	if len(values) != 1 {
		return false, false
	}
	switch values[0] {
	case "true":
		return true, true
	case "false":
		return false, true
	default:
		return false, false
	}
}
