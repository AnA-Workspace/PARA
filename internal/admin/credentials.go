package admin

import "net/http"

type credentialStatus struct {
	ID, Environment, Source, EffectiveSource string
	Present, EffectivePresent, Pending       bool
}

func credentialStatuses(r *http.Request, opts Options) ([]credentialStatus, error) {
	saved, err := opts.Operator.Credentials(r.Context())
	if err != nil {
		return nil, err
	}
	var result []credentialStatus
	for _, p := range opts.CredentialProviders {
		value, exists := saved[p.ID]
		running, runningExists := opts.EffectiveCredentials[p.ID]
		source, effective := "environment", "environment"
		present, effectivePresent := p.EnvironmentPresent, p.EnvironmentPresent
		if exists {
			source = "saved override"
			present = value != ""
		}
		if runningExists {
			effective = "saved override"
			effectivePresent = running != ""
		}
		result = append(result, credentialStatus{p.ID, p.Environment, source, effective, present, effectivePresent, exists != runningExists || value != running})
	}
	return result, nil
}
