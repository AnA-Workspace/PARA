package operator

import (
	"context"
	"errors"
	"strings"
)

// Credentials returns overrides, including empty values that suppress environment fallback.
// Values are plaintext secrets; callers must never render or log this map.
func (s *Store) Credentials(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT provider,secret FROM provider_credentials")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := map[string]string{}
	for rows.Next() {
		var id, secret string
		if err := rows.Scan(&id, &secret); err != nil {
			return nil, err
		}
		values[id] = secret
	}
	return values, rows.Err()
}

func (s *Store) SetCredential(ctx context.Context, id, action, secret string) error {
	switch id {
	case "groq", "openrouter", "gemini", "hoj":
	default:
		return errors.New("invalid provider")
	}
	switch action {
	case "reset":
		_, err := s.db.ExecContext(ctx, "DELETE FROM provider_credentials WHERE provider=?", id)
		return err
	case "delete":
		secret = ""
	case "save":
		if len(secret) < 1 || len(secret) > 512 || strings.ContainsAny(secret, " \t\r\n") {
			return errors.New("invalid credential")
		}
		for _, c := range secret {
			if c < 33 || c > 126 {
				return errors.New("invalid credential")
			}
		}
	default:
		return errors.New("invalid action")
	}
	_, err := s.db.ExecContext(ctx, "INSERT INTO provider_credentials VALUES (?,?) ON CONFLICT(provider) DO UPDATE SET secret=excluded.secret", id, secret)
	return err
}
