package admin

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"time"

	"para/internal/catalog"
	"para/internal/operator"
)

type hojStatus struct {
	Settings                    catalog.HOJSettings
	Running                     catalog.HOJSettings
	Saved, Pending, KeyPresent  bool
	KeyEnv                      string
	Routes                      int
	NeedsEvidence, NeedsConsent bool
}

func loadHOJ(ctx context.Context, cfg *catalog.Config, store *operator.Store) (*hojStatus, error) {
	running, keyEnv, keyPresent := cfg.HOJ()
	status := &hojStatus{Settings: running, Running: running, KeyEnv: keyEnv, KeyPresent: keyPresent}
	saved, err := store.HOJ(ctx)
	if err != nil {
		return nil, err
	}
	if saved != nil {
		status.Settings, status.Saved = *saved, true
		status.Pending = !saved.Equal(running)
	}
	for _, model := range cfg.Revalidate(time.Now()) {
		if model.Provider != "hoj" {
			continue
		}
		switch model.Status {
		case "ready":
			status.Routes++
		case "free_verification_required":
			status.NeedsEvidence = true
		case "data_consent_required":
			status.NeedsConsent = true
		}
	}
	return status, nil
}

func parseHOJForm(form url.Values, validate func(catalog.HOJSettings) error) (catalog.HOJSettings, error) {
	enabled, enabledOK := formBool(form["enabled"])
	noPaidOverflow, overflowOK := formBool(form["no_paid_overflow"])
	if !enabledOK || !overflowOK || len(form["models"]) != 1 || len(form) != 6 {
		return catalog.HOJSettings{}, errors.New("HOJ 설정 항목을 각각 한 번씩 입력하세요.")
	}
	var limits catalog.Limits
	for _, field := range []struct {
		name string
		dest *int
	}{{"rpm", &limits.RPM}, {"rpd", &limits.RPD}, {"tpm", &limits.TPM}} {
		values := form[field.name]
		if len(values) != 1 {
			return catalog.HOJSettings{}, errors.New("RPM, RPD, TPM을 각각 한 번씩 입력하세요.")
		}
		if values[0] == "" && !enabled {
			continue
		}
		n, err := strconv.Atoi(values[0])
		if err != nil || n < 0 {
			return catalog.HOJSettings{}, errors.New("RPM, RPD, TPM에는 0 이상의 정수를 입력하세요.")
		}
		*field.dest = n
	}
	settings, err := catalog.ParseHOJSettings(enabled, noPaidOverflow, limits, form.Get("models"))
	if errors.Is(err, catalog.ErrHOJModels) {
		return catalog.HOJSettings{}, errors.New("모델 YAML과 쿼리·프래그먼트가 없는 공식 HTTPS 근거 주소를 확인하세요.")
	}
	if err != nil {
		return catalog.HOJSettings{}, err
	}
	return settings, validate(settings)
}
