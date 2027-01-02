package phone

import (
	"archive/zip"
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strings"

	"github.com/fabianvf/kobo-progress-shim/internal/accounts"
	"github.com/fabianvf/kobo-progress-shim/internal/cwasync"
)

// A jailbroken Kindle reads with KOReader, which speaks this package's feed and
// sync already. The plugin fills in the login and fetches new books by itself,
// which KOReader's own catalog sync can't do well: it stops at the last book it
// fetched, so an older book moved to Currently Reading would never arrive.
//
//go:embed library.koplugin/*.lua
var plugin embed.FS

// Plugin writes the KOReader plugin as a zip with the reader's login inside.
// library is this package's public address.
func (s *Server) Plugin(ctx context.Context, user, library string, w io.Writer) error {
	l, ok, err := s.Login(ctx, user)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("phone: no login for the plugin")
	}
	z := zip.NewWriter(w)
	err = fs.WalkDir(plugin, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := plugin.ReadFile(name)
		if err != nil {
			return err
		}
		return add(z, name, data)
	})
	if err != nil {
		return err
	}
	login := fmt.Sprintf("-- Keep this private: it opens your library.\nreturn { library = %q, username = %q, password = %q }\n", library, l.Username, l.Password)
	if err := add(z, "library.koplugin/login.lua", []byte(login)); err != nil {
		return err
	}
	return z.Close()
}

func add(z *zip.Writer, name string, data []byte) error {
	f, err := z.Create(name)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return err
}

type kindleBook struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Author string `json:"author"`
	File   string `json:"file"` // below the library's address
}

// kindleBooks is what the plugin fetches by itself: the same books as the feed's
// Reading Now. The notice is the one a Kobo shows as an empty collection.
func (s *Server) kindleBooks(w http.ResponseWriter, r *http.Request, a accounts.Account) {
	shelves, err := s.store.Collections(r.Context(), a.Key())
	if err != nil {
		s.failed(w, a, err)
		return
	}
	library, err := s.books(r.Context())
	if err != nil {
		s.failed(w, a, err)
		return
	}
	wanted, notice := map[string]bool{}, ""
	for _, c := range shelves {
		if cwasync.IsNotice(c.Key) {
			notice = c.Name
		}
		if _, download := cwasync.OnPhone(c.Key); download {
			for _, uuid := range c.Items {
				wanted[uuid] = true
			}
		}
	}
	books := []kindleBook{}
	for _, b := range library {
		if wanted[b.UUID] && b.ID != 0 && b.Epub {
			// The names KOReader gives an author from the feed, so both make one file.
			author := strings.Join(b.Authors, ", ")
			if author == "" {
				author = "Unknown Author"
			}
			books = append(books, kindleBook{b.UUID, b.Title, author, "/books/file/" + b.UUID})
		}
	}
	answer(w, http.StatusOK, map[string]any{"books": books, "notice": notice})
}
