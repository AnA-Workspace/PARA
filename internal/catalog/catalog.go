// Package catalog validates operator attestations locally. It never fetches evidence URLs.
package catalog

import (
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
	adapter "para/internal/provider"
)

const (
	// ConfigVersion is the supported settings schema version. Omission means 1.
	ConfigVersion = 1
	// Auto is the public ID for the ordered fallback route.
	Auto             = "free/auto"
	verificationDays = 30
)

// Limits are the caps applied together to each shared quota group.
type Limits struct{ RPM, RPD, TPM int }

// Candidate carries credentials. Never log or serialize it as a model listing.
type Candidate struct {
	Provider, Model, Group string
	APIKey                 string `json:"-" yaml:"-"`
	Limits                 Limits
	Weight                 int
	features               Capabilities
	featuresVerified       time.Time
	verified               time.Time
}

// ID is the public model ID. Model alone is the upstream model ID.
func (c Candidate) ID() string { return c.Provider + "/" + c.Model }

// Config is the validated server settings and routing catalog.
type Config struct {
	Listen, DBPath string
	hoj            HOJSettings
	hojKeyEnv      string
	hojKeyPresent  bool
	RouterKey      string `json:"-" yaml:"-"`
	Strategy       string
	routes         []Candidate
	review         []Review
	aliases        []string
	byAlias        map[string]resolvedRoute
}

// Candidates returns a fresh copy in route declaration order.
func (c *Config) Candidates(id string) []Candidate {
	return c.EligibleCandidates(id, Requirements{}, time.Now()).Candidates
}

// Verified reports whether the model's free-policy attestation is still current.
func (r Candidate) Verified(now time.Time) bool {
	return current(r.verified, now)
}

func current(date, now time.Time) bool {
	return !date.IsZero() && !now.Before(date) && !expired(date, now)
}

// Models returns public IDs. An empty catalog has no auto route.
func (c *Config) Models() []string {
	ids := []string{}
	for _, r := range c.Candidates(Auto) {
		if len(ids) == 0 {
			ids = append(ids, Auto)
		}
		ids = append(ids, r.ID())
	}
	for _, id := range c.aliases {
		if len(c.Candidates(id)) > 0 {
			ids = append(ids, id)
		}
	}
	return ids
}

type File struct {
	credentials map[string]string
	Version     yaml.Node
	Routing     struct{ Strategy string }
	Server      struct {
		Listen      string
		AdminListen yaml.Node `yaml:"admin_listen"`
		DBPath      string    `yaml:"db_path"`
		KeyEnv      string    `yaml:"api_key_env"`
	}
	Providers     []provider
	LogicalModels []logicalModel `yaml:"logical_models"`
	Routes        []customRoute
}

type provider struct {
	ID          string
	KeyEnv      string `yaml:"api_key_env"`
	Group       string
	HOJSettings `yaml:",inline"`
}

// Require explicit booleans and integer limits. yaml.v3 otherwise accepts
// YAML 1.1 booleans such as "on" and truncates floats decoded into ints.
type yamlBool bool

func (b *yamlBool) UnmarshalYAML(node *yaml.Node) error {
	if node.ShortTag() != "!!bool" {
		return errors.New("expected a boolean")
	}
	var value bool
	if err := node.Decode(&value); err != nil {
		return err
	}
	*b = yamlBool(value)
	return nil
}

type yamlInt int

func (n *yamlInt) UnmarshalYAML(node *yaml.Node) error {
	if node.ShortTag() != "!!int" {
		return errors.New("expected an integer")
	}
	var value int
	if err := node.Decode(&value); err != nil {
		return err
	}
	*n = yamlInt(value)
	return nil
}

var (
	envName     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	token       = regexp.MustCompile(`^[!-~]+$`)
	name        = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	qualifiedID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*/[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
)

// Load reads one YAML document and resolves its environment variable references.
// It rejects invalid enabled entries. Missing provider keys and models without
// data-use consent are omitted from both automatic and pinned routes.
func Load(path string) (*Config, error) {
	return loadConfig(path, time.Now(), false)
}

func loadConfig(path string, now time.Time, audit bool) (*Config, error) {
	cfg, err := Read(path)
	if err != nil {
		return nil, err
	}
	return cfg.resolve(nil, now, audit, false)
}

// Read parses the catalog and validates the database and listener settings.
func Read(path string) (*File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot open catalog")
	}
	defer f.Close()
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	var cfg File
	// YAML diagnostics can contain raw input, including misplaced secrets.
	if dec.Decode(&cfg) != nil || dec.Decode(new(any)) != io.EOF {
		return nil, errors.New("expected one valid catalog YAML document with known fields")
	}
	if cfg.Version.Kind != 0 {
		var version yamlInt
		if cfg.Version.Kind != yaml.ScalarNode || cfg.Version.Decode(&version) != nil || int(version) != ConfigVersion {
			return nil, fmt.Errorf("catalog version must be the integer %d", ConfigVersion)
		}
	}
	if _, err := netip.ParseAddrPort(cfg.Listen()); err != nil {
		return nil, errors.New("server.listen requires IP:port")
	}
	if node := cfg.Server.AdminListen; node.Kind != 0 {
		addr, err := netip.ParseAddrPort(node.Value)
		if node.Kind != yaml.ScalarNode || node.ShortTag() != "!!str" || err != nil || !addr.Addr().IsLoopback() || addr.Addr().Zone() != "" {
			return nil, errors.New("server.admin_listen requires a loopback IP:port")
		}
	}
	if path := cfg.Server.DBPath; strings.TrimSpace(path) == "" || path == ":memory:" || strings.ContainsAny(path, "?#\x00") || strings.HasPrefix(path, "file:") {
		return nil, errors.New("server.db_path requires a persistent file path")
	}
	return &cfg, nil
}

func (cfg *File) Listen() string {
	if cfg.Server.Listen == "" {
		return "127.0.0.1:8080"
	}
	return cfg.Server.Listen
}

func (cfg *File) AdminListen() string { return cfg.Server.AdminListen.Value }

func (cfg *File) ExplicitLoopback() bool {
	addr, err := netip.ParseAddrPort(cfg.Server.Listen)
	return err == nil && addr.Addr().IsLoopback()
}

func (cfg *File) resolve(hoj *HOJSettings, now time.Time, audit, strictHOJ bool) (*Config, error) {
	s := cfg.Server
	if !envName.MatchString(s.KeyEnv) {
		return nil, errors.New("invalid server.api_key_env")
	}
	c := &Config{Listen: cfg.Listen(), DBPath: s.DBPath, RouterKey: os.Getenv(s.KeyEnv), Strategy: cfg.Routing.Strategy}
	if !audit && !token.MatchString(c.RouterKey) {
		return nil, errors.New("missing or invalid router key")
	}
	switch c.Strategy {
	case "":
		c.Strategy = "ordered"
	case "ordered", "weighted", "fastest", "adaptive":
	default:
		return nil, errors.New("invalid routing.strategy")
	}
	seen := map[string]bool{}
	groups := map[string]Limits{}
	keys := map[string]bool{c.RouterKey: true}
	providers := cfg.Providers
	if hoj != nil {
		providers = overrideHOJ(providers, *hoj)
	}
	c.hojKeyEnv = "HOJ_API_KEY"
	for i, p := range providers {
		if seen[p.ID] || !v1FreeCloudProvider(p.ID) || !adapter.Registered(p.ID) || !envName.MatchString(p.KeyEnv) {
			return nil, fmt.Errorf("provider %d: invalid or duplicate provider or invalid api_key_env", i+1)
		}
		seen[p.ID] = true
		if p.ID == "hoj" {
			c.hoj = p.HOJSettings
			c.hojKeyEnv = p.KeyEnv
		}
		if !p.Enabled {
			if p.ID == "hoj" && strictHOJ {
				// Disabled drafts may lack free evidence, but still need valid model fields.
				if err := new(Config).addModels(p, "", Limits{}, now, true, false); err != nil {
					return nil, err
				}
			}
			c.review = append(c.review, Review{Provider: p.ID, Status: "disabled"})
			continue
		}
		if !p.NoPaidOverflow || len(p.Models) == 0 {
			return nil, fmt.Errorf("%s requires no_paid_overflow and models", p.ID)
		}
		limits := Limits{RPM: int(p.Limits.RPM), RPD: int(p.Limits.RPD), TPM: int(p.Limits.TPM)}
		if !name.MatchString(p.Group) || limits.RPM <= 0 || limits.RPD <= 0 || limits.TPM <= 0 {
			return nil, fmt.Errorf("%s: group and positive RPM, RPD and TPM required", p.ID)
		}
		if previous, ok := groups[p.Group]; ok && previous != limits {
			return nil, fmt.Errorf("%s: inconsistent shared group limits", p.ID)
		}
		groups[p.Group] = limits
		key := cfg.providerKey(p.ID, p.KeyEnv)
		if key != "" && !audit {
			if !token.MatchString(key) || keys[key] {
				return nil, fmt.Errorf("%s: invalid or reused key", p.ID)
			}
			keys[key] = true
		}
		if err := c.addModels(p, key, limits, now, audit, p.ID == "hoj" && hoj != nil && !strictHOJ); err != nil {
			return nil, err
		}
	}
	if err := c.addAliases(cfg.LogicalModels, cfg.Routes); err != nil {
		return nil, err
	}
	c.hojKeyPresent = strings.TrimSpace(cfg.providerKey("hoj", c.hojKeyEnv)) != ""
	return c, nil
}

// This resolver only accepts the existing verified-free cloud adapters. Registering
// a transport alone must never admit it into V1 authorization or free/auto.
func v1FreeCloudProvider(id string) bool {
	switch id {
	case "groq", "openrouter", "gemini", "hoj":
		return true
	default:
		return false
	}
}

func (c *Config) addModels(p provider, key string, limits Limits, now time.Time, audit, allowExpired bool) error {
	seen := map[string]bool{}
	for i, m := range p.Models {
		base, allowed := adapter.ModelBase(p.ID, m.ID)
		if !allowed || (!name.MatchString(base) && !qualifiedID.MatchString(base)) || seen[m.ID] {
			return fmt.Errorf("%s model %d: invalid or duplicate ID", p.ID, i+1)
		}
		seen[m.ID] = true
		date := evidenceDate(p.ID, m.Evidence, m.VerifiedAt, bool(m.FreeVerified))
		r := Candidate{Provider: p.ID, Model: m.ID, Group: p.Group, Limits: limits, APIKey: key, verified: date, Weight: int(m.Weight)}
		if r.Weight < 0 || r.Weight > 1000 {
			return fmt.Errorf("%s model %d: weight must be between 0 and 1000", p.ID, i+1)
		}
		if r.Weight == 0 {
			r.Weight = 1
		}
		f := m.Capabilities
		r.features = Capabilities{bool(f.Tools), bool(f.ToolsStream), bool(f.JSONMode), bool(f.JSONModeStream)}
		if r.features.ToolsStream && !r.features.Tools || r.features.JSONModeStream && !r.features.JSONMode {
			return fmt.Errorf("%s model %d: streaming requires the corresponding base capability", p.ID, i+1)
		}
		r.featuresVerified = evidenceDate(p.ID, f.Evidence, f.VerifiedAt, r.features != (Capabilities{}))
		if m.ContextTokens < 0 {
			return fmt.Errorf("%s model %d: context_tokens must be non-negative", p.ID, i+1)
		}
		review := Review{Provider: p.ID, Model: m.ID, Group: p.Group, Limits: limits, Status: "ready", freeDate: date, featureDate: r.featuresVerified, features: r.features, contextTokens: int(m.ContextTokens)}
		switch m.DataUse {
		case "no_train":
		case "", "unknown", "may_train":
			if !m.AllowDataUse {
				review.Status = "data_consent_required"
			}
		default:
			return fmt.Errorf("%s model %d: invalid data_use", p.ID, i+1)
		}
		if key == "" && review.Status == "ready" {
			review.Status = "missing_key"
		}
		if !r.Verified(now) && !audit && !(allowExpired && !date.IsZero() && !now.Before(date)) {
			return fmt.Errorf("%s model %d: current free verification required", p.ID, i+1)
		}
		if r.Verified(now) && review.Status == "ready" {
			c.routes = append(c.routes, r)
			review.routeIndex = len(c.routes)
		}
		c.review = append(c.review, review)
	}
	return nil
}
