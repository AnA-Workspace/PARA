package catalog

import "os"

// CredentialProvider contains only public identity and environment presence.
type CredentialProvider struct {
	ID, Environment    string
	EnvironmentPresent bool
}

func (cfg *File) CredentialProviders() []CredentialProvider {
	var result []CredentialProvider
	seen := map[string]bool{}
	for _, p := range cfg.Providers {
		switch p.ID {
		case "groq", "openrouter", "gemini", "hoj":
		default:
			continue
		}
		result = append(result, CredentialProvider{p.ID, p.KeyEnv, os.Getenv(p.KeyEnv) != ""})
		seen[p.ID] = true
	}
	if !seen["hoj"] {
		result = append(result, CredentialProvider{"hoj", "HOJ_API_KEY", os.Getenv("HOJ_API_KEY") != ""})
	}
	return result
}

// WithCredentials copies the file with startup overrides; it does not change process environment.
func (cfg *File) WithCredentials(values map[string]string) *File {
	copy := *cfg
	copy.credentials = values
	return &copy
}
func (cfg *File) providerKey(id, env string) string {
	if value, ok := cfg.credentials[id]; ok {
		return value
	}
	return os.Getenv(env)
}
