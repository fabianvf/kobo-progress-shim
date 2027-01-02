package store

import (
	"context"
	"database/sql"
	"errors"
)

// What a reader reads on, besides their phone.
const (
	Kobo   = "kobo"
	Kindle = "kindle"
	Both   = "both"
)

// Device is the reader's choice on the setup page. Kobo is the default, which is
// what everyone who joined before there was a choice has.
func (s *Store) Device(ctx context.Context, user string) (string, error) {
	var device string
	err := s.db.QueryRowContext(ctx, `SELECT device FROM reading_on WHERE user = ?`, user).Scan(&device)
	if errors.Is(err, sql.ErrNoRows) {
		return Kobo, nil
	}
	return device, err
}

func (s *Store) SetDevice(ctx context.Context, user, device string) error {
	if device != Kobo && device != Kindle && device != Both {
		return errors.New("store: unknown device")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO reading_on (user, device) VALUES (?, ?)
		ON CONFLICT (user) DO UPDATE SET device = excluded.device`, user, device)
	return err
}
