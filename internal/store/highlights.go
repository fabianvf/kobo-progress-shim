package store

import (
	"context"
	"encoding/json"
	"time"
)

// Highlight is one highlight, note or dog-ear a Kobo sent, kept as it was sent
// so the Kobo can be given exactly the same back.
type Highlight struct {
	EntitlementID string
	ID            string
	Title         string // of the book, as CWA had it
	Authors       []string
	Raw           json.RawMessage
}

// HighlightsOn says whether the reader wants their Kobo's highlights saved.
func (s *Store) HighlightsOn(ctx context.Context, user string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM highlights_on WHERE user = ?`, user).Scan(&n)
	return n > 0, err
}

func (s *Store) SetHighlightsOn(ctx context.Context, user string, on bool) error {
	query := `DELETE FROM highlights_on WHERE user = ?`
	if on {
		query = `INSERT INTO highlights_on (user) VALUES (?) ON CONFLICT DO NOTHING`
	}
	_, err := s.db.ExecContext(ctx, query, user)
	return err
}

// SaveHighlights saves what a Kobo changed in one book, all of it or none. A
// deleted one keeps its id with nothing in it, so an older copy doesn't bring it
// back.
func (s *Store) SaveHighlights(ctx context.Context, user string, changed []Highlight, book string, deleted []string) error {
	return s.saveHighlights(ctx, user, changed, book, deleted, `DO UPDATE SET title = excluded.title, authors = excluded.authors, data = excluded.data`)
}

// AddHighlights saves only the ones never seen before, deleted ones included.
func (s *Store) AddHighlights(ctx context.Context, user string, found []Highlight) error {
	return s.saveHighlights(ctx, user, found, "", nil, `DO NOTHING`)
}

func (s *Store) saveHighlights(ctx context.Context, user string, list []Highlight, book string, deleted []string, conflict string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	put := `INSERT INTO highlights (user, entitlement_id, id, title, authors, data) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (user, entitlement_id, id) `
	for _, h := range list {
		authors, err := json.Marshal(h.Authors)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, put+conflict, user, h.EntitlementID, h.ID, h.Title, string(authors), string(h.Raw)); err != nil {
			return err
		}
	}
	for _, id := range deleted {
		if _, err := tx.ExecContext(ctx, put+`DO UPDATE SET data = ''`, user, book, id, "", "null", ""); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Highlights returns the reader's, for one book or, with book empty, all of them.
func (s *Store) Highlights(ctx context.Context, user, book string) ([]Highlight, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT entitlement_id, id, title, authors, data FROM highlights
		WHERE user = ? AND (? = '' OR entitlement_id = ?) AND data != '' ORDER BY title, entitlement_id, id`, user, book, book)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Highlight
	for rows.Next() {
		var h Highlight
		var authors, data string
		if err := rows.Scan(&h.EntitlementID, &h.ID, &h.Title, &authors, &data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(authors), &h.Authors); err != nil {
			return nil, err
		}
		h.Raw = json.RawMessage(data)
		out = append(out, h)
	}
	return out, rows.Err()
}

// HasHighlights says whether anyone has any in the book, deleted ones included.
func (s *Store) HasHighlights(ctx context.Context, book string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM highlights WHERE entitlement_id = ? LIMIT 1)`, book).Scan(&n)
	return n > 0, err
}

// KoboLogin is a hash of something a Kobo sends with every request, and whose
// Kobo sent it. An empty User means more than one reader's did.
type KoboLogin struct {
	Hash string
	User string
	Seen time.Time
}

// KoboLogins returns those seen since the given time and forgets the rest.
func (s *Store) KoboLogins(ctx context.Context, since time.Time) ([]KoboLogin, error) {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM kobo_logins WHERE seen < ?`, since.UTC().Format(time.RFC3339)); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT hash, user, seen FROM kobo_logins`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []KoboLogin
	for rows.Next() {
		var l KoboLogin
		var seen string
		if err := rows.Scan(&l.Hash, &l.User, &seen); err != nil {
			return nil, err
		}
		if l.Seen, err = time.Parse(time.RFC3339, seen); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *Store) PutKoboLogin(ctx context.Context, l KoboLogin) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO kobo_logins (hash, user, seen) VALUES (?, ?, ?)
		ON CONFLICT (hash) DO UPDATE SET user = excluded.user, seen = excluded.seen`, l.Hash, l.User, l.Seen.UTC().Format(time.RFC3339))
	return err
}
