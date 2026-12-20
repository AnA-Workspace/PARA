package catalog

import (
	"errors"
	"io"
	"net/url"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	adapter "para/internal/provider"
)

// HOJSettings holds editable provider settings. The key reference and quota
// group stay in YAML, and the key itself stays in the environment.
type HOJSettings struct {
	Enabled        yamlBool
	NoPaidOverflow yamlBool `yaml:"no_paid_overflow"`
	Limits         struct{ RPM, RPD, TPM yamlInt }
	Models         []model
}

type model struct {
	ID            string
	FreeVerified  yamlBool `yaml:"free_verified"`
	Evidence      string
	VerifiedAt    string   `yaml:"verified_at"`
	DataUse       string   `yaml:"data_use,omitempty"`
	AllowDataUse  yamlBool `yaml:"allow_data_use,omitempty"`
	Weight        yamlInt  `yaml:",omitempty"`
	ContextTokens yamlInt  `yaml:"context_tokens,omitempty"`
	Capabilities  struct {
		Tools          yamlBool `yaml:"tools,omitempty"`
		ToolsStream    yamlBool `yaml:"tools_stream,omitempty"`
		JSONMode       yamlBool `yaml:"json_mode,omitempty"`
		JSONModeStream yamlBool `yaml:"json_mode_stream,omitempty"`
		Evidence       string   `yaml:",omitempty"`
		VerifiedAt     string   `yaml:"verified_at,omitempty"`
	} `yaml:",omitempty"`
}

var ErrHOJModels = errors.New("invalid HOJ model YAML or evidence URL")

// ParseHOJSettings accepts the dashboard fields and a list in the catalog's
// models format. Evidence links in the editor must not include queries or fragments.
func ParseHOJSettings(enabled, noPaidOverflow bool, limits Limits, models string) (HOJSettings, error) {
	s := HOJSettings{Enabled: yamlBool(enabled), NoPaidOverflow: yamlBool(noPaidOverflow)}
	s.Limits.RPM, s.Limits.RPD, s.Limits.TPM = yamlInt(limits.RPM), yamlInt(limits.RPD), yamlInt(limits.TPM)
	if limits.RPM < 0 || limits.RPD < 0 || limits.TPM < 0 {
		return HOJSettings{}, errors.New("RPM, RPD, TPM에는 0 이상의 정수를 입력하세요.")
	}
	if strings.TrimSpace(models) == "" {
		return s, nil
	}
	dec := yaml.NewDecoder(strings.NewReader(models))
	dec.KnownFields(true)
	if err := dec.Decode(&s.Models); err != nil || dec.Decode(new(any)) != io.EOF {
		return HOJSettings{}, ErrHOJModels
	}
	for _, m := range s.Models {
		for _, evidence := range []string{m.Evidence, m.Capabilities.Evidence} {
			if evidence != "" && (!adapter.OfficialEvidence("hoj", evidence) || publicEvidence(evidence) != evidence) {
				return HOJSettings{}, ErrHOJModels
			}
		}
	}
	return s, nil
}

func publicEvidence(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || !adapter.OfficialEvidence("hoj", raw) {
		return ""
	}
	u.RawQuery, u.ForceQuery = "", false
	u.Fragment, u.RawFragment = "", ""
	return u.String()
}

func (s HOJSettings) ModelsYAML() string {
	if len(s.Models) == 0 {
		return ""
	}
	models := slices.Clone(s.Models)
	for i := range models {
		models[i].Evidence = publicEvidence(models[i].Evidence)
		models[i].Capabilities.Evidence = publicEvidence(models[i].Capabilities.Evidence)
	}
	data, _ := yaml.Marshal(models)
	return string(data)
}

func (s HOJSettings) Equal(other HOJSettings) bool {
	return s.Enabled == other.Enabled && s.NoPaidOverflow == other.NoPaidOverflow &&
		s.Limits == other.Limits && slices.Equal(s.Models, other.Models)
}

func (c *Config) HOJ() (settings HOJSettings, keyEnv string, keyPresent bool) {
	return c.hoj, c.hojKeyEnv, c.hojKeyPresent
}

func overrideHOJ(providers []provider, settings HOJSettings) []provider {
	providers = slices.Clone(providers)
	for i := range providers {
		if providers[i].ID == "hoj" {
			providers[i].HOJSettings = settings
			return providers
		}
	}
	return append(providers, provider{ID: "hoj", KeyEnv: "HOJ_API_KEY", Group: "hoj", HOJSettings: settings})
}

// Resolve applies the saved HOJ override at startup. Expired evidence in a
// previously saved override stays visible but closes the affected route.
func (cfg *File) Resolve(hoj *HOJSettings) (*Config, error) {
	return cfg.resolve(hoj, time.Now(), false, false)
}

// ValidateHOJ requires current free evidence for every enabled HOJ model,
// including when the provider key is absent. It also checks shared settings
// against the other providers without modifying the running catalog.
func (cfg *File) ValidateHOJ(hoj HOJSettings) error {
	_, err := cfg.resolve(&hoj, time.Now(), false, true)
	return err
}
