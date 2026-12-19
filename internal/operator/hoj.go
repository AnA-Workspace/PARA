package operator

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"para/internal/catalog"
)

func (s *Store) HOJ(ctx context.Context) (*catalog.HOJSettings, error) {
	var data []byte
	err := s.db.QueryRowContext(ctx, `SELECT settings FROM hoj_override WHERE singleton=1`).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var settings catalog.HOJSettings
	if err := json.Unmarshal(data, &settings); err != nil {
		return nil, errors.New("cannot decode saved HOJ settings")
	}
	return &settings, nil
}

func (s *Store) SetHOJ(ctx context.Context, settings catalog.HOJSettings) error {
	data, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO hoj_override VALUES (1,?)
 ON CONFLICT(singleton) DO UPDATE SET settings=excluded.settings`, data)
	return err
}
