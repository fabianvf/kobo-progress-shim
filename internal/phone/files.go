package phone

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fabianvf/kobo-progress-shim/internal/cwasync"
	"github.com/fabianvf/kobo-progress-shim/internal/place"
)

// files keeps books from CWA on disk. Both a download and working out a place
// need them, and CWA writes its metadata into the file on every download, which
// is slow, and could change the checksum the phone knows the book by.
type files struct {
	cwa   Library
	dir   string
	limit int64
	mu    sync.Mutex
}

func (f *files) open(ctx context.Context, b cwasync.Book, format string) (*os.File, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	version := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, b.Updated)
	name := filepath.Join(f.dir, fmt.Sprintf("%d-%s.%s", b.ID, version, format))
	if file, err := os.Open(name); err == nil {
		now := time.Now()
		os.Chtimes(name, now, now) // the oldest use goes first in trim
		return file, nil
	}
	if err := os.MkdirAll(f.dir, 0o700); err != nil {
		return nil, err
	}
	part, err := os.CreateTemp(f.dir, "part-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(part.Name())
	err = f.cwa.Download(ctx, b.ID, format, part)
	if err := errors.Join(err, part.Close()); err != nil {
		return nil, err
	}
	if err := os.Rename(part.Name(), name); err != nil {
		return nil, err
	}
	f.trim(name)
	return os.Open(name)
}

// trim deletes the least recently used files over the limit, never keep. A file
// being sent stays readable after it's deleted.
func (f *files) trim(keep string) {
	entries, err := os.ReadDir(f.dir)
	if err != nil {
		return
	}
	var infos []os.FileInfo
	var total int64
	for _, e := range entries {
		if info, err := e.Info(); err == nil {
			infos = append(infos, info)
			total += info.Size()
		}
	}
	slices.SortFunc(infos, func(a, b os.FileInfo) int { return a.ModTime().Compare(b.ModTime()) })
	for _, info := range infos {
		if total <= f.limit {
			return
		}
		if name := filepath.Join(f.dir, info.Name()); name != keep && os.Remove(name) == nil {
			total -= info.Size()
		}
	}
}

// book opens a file for working out places. Close it after.
func (f *files) book(ctx context.Context, b cwasync.Book, format string) (*place.Book, io.Closer, error) {
	file, err := f.open(ctx, b, format)
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, nil, err
	}
	opened, err := place.Open(file, info.Size())
	if err != nil {
		file.Close()
		return nil, nil, err
	}
	return opened, file, nil
}

// checksum is how KOReader and Readest name a file: an MD5 of a kilobyte at the
// start and at each power of four kilobytes.
func checksum(file io.ReaderAt, size int64) (string, error) {
	sum := md5.New()
	buf := make([]byte, 1024)
	at := int64(0)
	for i := 0; i <= 11 && at < size; i++ {
		n, err := file.ReadAt(buf, at)
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		sum.Write(buf[:n])
		at = 1024 << (2 * i)
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}
