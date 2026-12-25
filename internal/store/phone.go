package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// PhoneLogin is one reader's login for their phone, still sealed.
type PhoneLogin struct {
	User   string
	Sealed []byte
	Seen   time.Time // when a phone last used it, zero if never
}

func (s *Store) PhoneLogins(ctx context.Context) ([]PhoneLogin, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT user, sealed, seen FROM phone_logins`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PhoneLogin
	for rows.Next() {
		var l PhoneLogin
		var seen string
		if err := rows.Scan(&l.User, &l.Sealed, &seen); err != nil {
			return nil, err
		}
		l.Seen, _ = time.Parse(time.RFC3339, seen)
		out = append(out, l)
	}
	return out, rows.Err()
}

// PutPhoneLogin replaces the reader's login. A nil sealed removes it.
func (s *Store) PutPhoneLogin(ctx context.Context, user string, sealed []byte) error {
	if sealed == nil {
		_, err := s.db.ExecContext(ctx, `DELETE FROM phone_logins WHERE user = ?`, user)
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO phone_logins (user, sealed) VALUES (?, ?)
		ON CONFLICT (user) DO UPDATE SET sealed = excluded.sealed, seen = ''`, user, sealed)
	return err
}

func (s *Store) SawPhone(ctx context.Context, user string, when time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE phone_logins SET seen = ? WHERE user = ?`, when.UTC().Format(time.RFC3339), user)
	return err
}

// PhoneFile finds the book a phone means by its file's checksum.
func (s *Store) PhoneFile(ctx context.Context, document string) (string, bool, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT entitlement_id FROM phone_files WHERE document = ?`, document).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return id, err == nil, err
}

func (s *Store) PutPhoneFile(ctx context.Context, document, id string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO phone_files (document, entitlement_id) VALUES (?, ?)
		ON CONFLICT (document) DO UPDATE SET entitlement_id = excluded.entitlement_id`, document, id)
	return err
}

// PhonePlace is where a reader's phone last was in a book, and what's still to
// be passed on.
type PhonePlace struct {
	User          string
	EntitlementID string
	Pointer       string  // the phone's own words for the place
	Percent       float64 // of the whole book, 0 to 100
	Device        string
	DeviceID      string
	At            time.Time
	// Kobo and Report are set while the place hasn't gone to the Kobo, through
	// CWA, or to Hardcover. Waiting is when the oldest unreported page was.
	Kobo    bool
	Report  bool
	Waiting time.Time
	Tries   int
	// PushedValue and PushedSource are the Kobo place last sent, to tell it from
	// one the Kobo reported itself.
	PushedValue  string
	PushedSource string
}

func (s *Store) PhonePlace(ctx context.Context, user, id string) (PhonePlace, bool, error) {
	var data string
	err := s.db.QueryRowContext(ctx, `SELECT data FROM phone_places WHERE user = ? AND entitlement_id = ?`, user, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return PhonePlace{}, false, nil
	}
	if err != nil {
		return PhonePlace{}, false, err
	}
	var p PhonePlace
	return p, true, json.Unmarshal([]byte(data), &p)
}

// UpdatePhonePlace changes one place inside a transaction, so passing a place on
// can't overwrite a page the phone turned meanwhile.
func (s *Store) UpdatePhonePlace(ctx context.Context, user, id string, fn func(*PhonePlace)) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var p PhonePlace
	var data string
	err = tx.QueryRowContext(ctx, `SELECT data FROM phone_places WHERE user = ? AND entitlement_id = ?`, user, id).Scan(&data)
	switch {
	case err == nil:
		if err := json.Unmarshal([]byte(data), &p); err != nil {
			return err
		}
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	fn(&p)
	p.User, p.EntitlementID = user, id
	saved, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO phone_places (user, entitlement_id, data) VALUES (?, ?, ?)
		ON CONFLICT (user, entitlement_id) DO UPDATE SET data = excluded.data`, user, id, string(saved)); err != nil {
		return err
	}
	return tx.Commit()
}

// WaitingPhonePlaces returns the places not passed on yet.
func (s *Store) WaitingPhonePlaces(ctx context.Context) ([]PhonePlace, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT data FROM phone_places
		WHERE json_extract(data, '$.Kobo') = 1 OR json_extract(data, '$.Report') = 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PhonePlace
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var p PhonePlace
		if err := json.Unmarshal([]byte(data), &p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// PhoneShelves saves which shelf each book is on now, and returns when each got
// there, now for one that's new or moved.
func (s *Store) PhoneShelves(ctx context.Context, user string, shelves map[string]string, now time.Time) (map[string]time.Time, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	out := map[string]time.Time{}
	for id, shelf := range shelves {
		var since string
		err := tx.QueryRowContext(ctx, `SELECT since FROM phone_shelves WHERE user = ? AND entitlement_id = ? AND shelf = ?`, user, id, shelf).Scan(&since)
		if err == nil {
			out[id], _ = time.Parse(time.RFC3339, since)
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		out[id] = now
		if _, err := tx.ExecContext(ctx, `INSERT INTO phone_shelves (user, entitlement_id, shelf, since) VALUES (?, ?, ?, ?)
			ON CONFLICT (user, entitlement_id) DO UPDATE SET shelf = excluded.shelf, since = excluded.since`, user, id, shelf, now.UTC().Format(time.RFC3339)); err != nil {
			return nil, err
		}
	}
	return out, tx.Commit()
}
