// Package catalog validates operator attestations locally. It never fetches evidence URLs.
package catalog

import (
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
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
	verified               time.Time
}

// ID is the public model ID. Model alone is the upstream model ID.
func (c Candidate) ID() string { return c.Provider + "/" + c.Model }

// Config is the validated server settings and routing catalog.
type Config struct {
	Listen, DBPath string
	RouterKey      string `json:"-" yaml:"-"`
	routes         []Candidate
}

// Candidates returns a copy in provider/model declaration order, or at most
// one exact pinned match. Recheck freshness even on long-running servers.
func (c *Config) Candidates(id string) []Candidate {
	now := time.Now()
	var matches []Candidate
	for _, r := range c.routes {
		if (id == Auto || id == r.ID()) && r.Verified(now) {
			matches = append(matches, r)
		}
	}
	return matches
}

// Verified reports whether the model's free-policy attestation is still current.
func (r Candidate) Verified(now time.Time) bool {
	return !now.Before(r.verified) && now.Before(r.verified.AddDate(0, 0, verificationDays))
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
	return ids
}

type file struct {
	Server struct {
		Listen string
		DBPath string `yaml:"db_path"`
		KeyEnv string `yaml:"api_key_env"`
	}
	Providers []provider
}

type provider struct {
	ID             string
	Enabled        yamlBool
	KeyEnv         string   `yaml:"api_key_env"`
	NoPaidOverflow yamlBool `yaml:"no_paid_overflow"`
	Group          string
	Limits         struct{ RPM, RPD, TPM yamlInt }
	Models         []struct {
		ID           string
		FreeVerified yamlBool `yaml:"free_verified"`
		Evidence     string
		VerifiedAt   string   `yaml:"verified_at"`
		DataUse      string   `yaml:"data_use"`
		AllowDataUse yamlBool `yaml:"allow_data_use"`
	}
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

func official(id, raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Path == "" || u.Path == "/" {
		return false
	}
	host := strings.ToLower(u.Host)
	switch id {
	case "groq":
		return host == "console.groq.com" || host == "groq.com"
	case "gemini":
		return host == "ai.google.dev" || host == "aistudio.google.com"
	case "openrouter":
		return host == "openrouter.ai"
	}
	return false
}

// Load reads one YAML document and resolves its environment variable references.
// It rejects invalid enabled entries. Missing provider keys and models without
// data-use consent are omitted from both automatic and pinned routes.
func Load(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot open catalog")
	}
	defer f.Close()
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	var cfg file
	// YAML diagnostics can contain raw input, including misplaced secrets.
	if dec.Decode(&cfg) != nil || dec.Decode(new(any)) != io.EOF {
		return nil, errors.New("expected one valid catalog YAML document with known fields")
	}
	s := cfg.Server
	if s.Listen == "" {
		s.Listen = "127.0.0.1:8080"
	}
	if _, err := netip.ParseAddrPort(s.Listen); err != nil {
		return nil, errors.New("server.listen requires IP:port")
	}
	if strings.TrimSpace(s.DBPath) == "" || s.DBPath == ":memory:" || strings.ContainsAny(s.DBPath, "?#\x00") || strings.HasPrefix(s.DBPath, "file:") {
		return nil, errors.New("server.db_path requires a persistent file path")
	}
	if !envName.MatchString(s.KeyEnv) {
		return nil, errors.New("invalid server.api_key_env")
	}
	c := &Config{Listen: s.Listen, DBPath: s.DBPath, RouterKey: os.Getenv(s.KeyEnv)}
	if !token.MatchString(c.RouterKey) {
		return nil, errors.New("missing or invalid router key")
	}
	seen := map[string]bool{}
	groups := map[string]Limits{}
	keys := map[string]bool{c.RouterKey: true}
	now := time.Now()
	for i, p := range cfg.Providers {
		if seen[p.ID] || (p.ID != "groq" && p.ID != "gemini" && p.ID != "openrouter") || !envName.MatchString(p.KeyEnv) {
			return nil, fmt.Errorf("provider %d: invalid or duplicate provider or invalid api_key_env", i+1)
		}
		seen[p.ID] = true
		if !p.Enabled {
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
		key := os.Getenv(p.KeyEnv)
		if key != "" {
			if !token.MatchString(key) || keys[key] {
				return nil, fmt.Errorf("%s: invalid or reused key", p.ID)
			}
			keys[key] = true
		}
		if err := c.addModels(p, key, limits, now); err != nil {
			return nil, err
		}
	}
	return c, nil
}

func (c *Config) addModels(p provider, key string, limits Limits, now time.Time) error {
	seen := map[string]bool{}
	for i, m := range p.Models {
		valid := name.MatchString(m.ID) || qualifiedID.MatchString(m.ID)
		if p.ID == "openrouter" {
			base, ok := strings.CutSuffix(m.ID, ":free")
			valid = ok && qualifiedID.MatchString(base)
		}
		if !valid || seen[m.ID] {
			return fmt.Errorf("%s model %d: invalid or duplicate ID", p.ID, i+1)
		}
		seen[m.ID] = true
		date, err := time.Parse(time.DateOnly, m.VerifiedAt)
		r := Candidate{Provider: p.ID, Model: m.ID, Group: p.Group, Limits: limits, APIKey: key, verified: date}
		if err != nil || !r.Verified(now) || !bool(m.FreeVerified) || !official(p.ID, m.Evidence) {
			return fmt.Errorf("%s model %d: current free verification required", p.ID, i+1)
		}
		switch m.DataUse {
		case "no_train":
		case "", "unknown", "may_train":
			if !m.AllowDataUse {
				continue
			}
		default:
			return fmt.Errorf("%s model %d: invalid data_use", p.ID, i+1)
		}
		if key != "" {
			c.routes = append(c.routes, r)
		}
	}
	return nil
}
