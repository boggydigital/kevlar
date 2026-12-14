//go:build unix

package kevlar

import (
	"io"
	"iter"
)

// KeyValues is the public read/write contract of the store. Reads return errors rather
// than silently serving stale or empty data: a log that cannot be read is an error, not a
// zero value.
type KeyValues interface {
	Len() (int, error)
	Keys() (iter.Seq[string], error)
	Has(key string) (bool, error)

	Get(key string) (io.ReadCloser, error)
	Set(key string, data io.Reader) error
	Cut(key string) error
	Verify(key string) error

	Since(ts int64, mts ...MutationType) (iter.Seq2[string, MutationType], error)

	LogModTime(key string) (int64, error)
	FileModTime(key string) (int64, error)
	Close() error
}
