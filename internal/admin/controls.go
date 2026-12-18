package admin

import (
	"context"
	"errors"
	"html/template"
	"mime"
	"net/http"

	"para/internal/operator"
)

type controls struct {
	CodexEnabled     bool
	Current, Default string
	Strategies       []string
	Keys             []operator.Key
}

func loadControls(ctx context.Context, store *operator.Store, defaultStrategy string) (*controls, error) {
	current, err := store.Strategy(ctx)
	if err != nil {
		return nil, err
	}
	if current == "" {
		current = defaultStrategy
	}
	keys, err := store.ListKeys(ctx)
	if err != nil {
		return nil, err
	}
	enabled, err := store.CodexEnabled(ctx)
	if err != nil {
		return nil, err
	}
	return &controls{CodexEnabled: enabled, Current: current, Default: defaultStrategy, Strategies: operator.Strategies(), Keys: keys}, nil
}

func writeOperator(w http.ResponseWriter, r *http.Request, csrf *http.CrossOriginProtection, store *operator.Store) {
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
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	if err := r.ParseForm(); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "요청 본문이 너무 큽니다.", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "입력 형식이 올바르지 않습니다.", http.StatusBadRequest)
		return
	}

	ctx := r.Context()
	var err error
	switch r.URL.Path {
	case "/admin/codex":
		err = store.SetCodexEnabled(ctx, r.PostForm.Get("enabled") == "true")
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
