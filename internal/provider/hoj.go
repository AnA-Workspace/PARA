package provider

import "strings"

// HOJ's Developer API documents OpenAI-compatible Bearer authentication and
// chat JSON/SSE. Model IDs and free eligibility are account-dependent; catalog
// attestations remain mandatory. Source: https://aiapi.hoj.kr/developers
func init() {
	register("hoj", adapter{
		endpoint:      "https://aiapi.hoj.kr/api/v1/chat/completions",
		evidenceHosts: []string{"aiapi.hoj.kr"},
		// The provider's auto route can select paid models.
		modelBase: func(model string) (string, bool) {
			return model, !strings.EqualFold(model, "auto")
		},
	})
}
