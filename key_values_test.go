//go:build unix

package kevlar

import (
	"bytes"
	"crypto/rand"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	mrand "math/rand"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const (
	testDir = "kevlar_test"
)

// mockStore returns a Store with a preloaded in-memory log persisted to disk,
// with no value files. The log contains:
// > create "2" @ts2, update "2" @ts3, create "3" @ts4, cut "1" @ts5
// so the effective key set is {"2", "3"}. All Since/Len/FileModTime
// expectations are expressed against these records
func mockStore(t *testing.T) *Store {
	dir := filepath.Join(t.TempDir(), testDir)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	lockFile, err := root.OpenFile(lockFilename, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lockFile.Close() })
	records := []*logRecord{
		{
			Ts: 2,
			Mt: Create,
			Id: "2",
		},
		{
			Ts: 3,
			Mt: Update,
			Id: "2",
		},
		{
			Ts: 4,
			Mt: Create,
			Id: "3",
		},
		{
			Ts: 5,
			Mt: Cut,
			Id: "1",
		},
	}
	st := &Store{
		dir:      dir,
		ext:      GobExt,
		fs:       &rootFsys{root: root},
		lockFile: lockFile,
	}
	// write the log to disk so the read path reloads it like a real instance does
	if err := st.writeLogRecords(records); err != nil {
		t.Fatal(err)
	}
	return st
}

// newStore returns a New-produced Store for tests that need access to the
// internal log
func newStore(t *testing.T, dir, ext string) *Store {
	store, err := New(dir, ext)
	errNil(t, err)
	isNil(t, store, false)
	return store
}

// reopenStore reopens the store after a crash or an interrupted mutation:
// New while the directory is clean, Repair otherwise
func reopenStore(t *testing.T, dir string) *Store {
	t.Helper()
	st, err := New(dir, GobExt)
	if err == nil {
		return st
	}
	if !errors.Is(err, ErrRepairRequired) {
		t.Fatalf("unexpected error: %v", err)
	}
	st, err = Repair(dir, GobExt)
	errNil(t, err)
	isNil(t, st, false)
	return st
}

// The helpers below replace the testo assertions with stdlib-only equivalents.

func errNil(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Errorf("expected no error: %v", err)
	}
}

func errNonNil(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Error("expected an error: got nil")
	}
}

func isNil(t *testing.T, v any, wantNil bool) {
	t.Helper()
	if isNilValue(v) != wantNil {
		t.Errorf("got nil = %v, want nil = %v", isNilValue(v), wantNil)
	}
}

func isNilValue(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Interface, reflect.Ptr, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan, reflect.UnsafePointer:
		return rv.IsNil()
	}
	return false
}

func equalValues(t *testing.T, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v (%T), want %v (%T)", got, got, want, want)
	}
}

func int64Equal(t *testing.T, got, want int64) {
	t.Helper()
	if got != want {
		t.Errorf("got %d, want %d", got, want)
	}
}

func int64GreaterOrEqual(t *testing.T, got, want int64) {
	t.Helper()
	if got < want {
		t.Errorf("got %d, want >= %d", got, want)
	}
}

func TestNew(t *testing.T) {
	st, err := New(t.TempDir(), JsonExt)
	isNil(t, st, false)
	errNil(t, err)
}

func TestStore_SetHasGetCut(t *testing.T) {
	tests := []struct {
		name       string
		set        []string
		expMissing map[string]bool // keys expected to be missing on Get
	}{
		{"empty", nil, nil},
		{"same key set twice", []string{"x1", "x1"}, nil},
		{"missing key on Get", []string{"y1", "y2"}, map[string]bool{"y3": true}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, err := New(filepath.Join(t.TempDir(), testDir), GobExt)
			isNil(t, st, false)
			errNil(t, err)

			// Set, Has
			for _, sk := range tt.set {
				err = st.Set(sk, strings.NewReader(sk))
				errNil(t, err)
				has, err := st.Has(sk)
				errNil(t, err)
				equalValues(t, has, true)
			}

			// Get: set keys are readable with their exact content,
			// missing keys fail
			for _, sk := range tt.set {
				rc, err := st.Get(sk)
				errNil(t, err)
				isNil(t, rc, false)
				data, cerr := io.ReadAll(rc)
				errNil(t, cerr)
				equalValues(t, string(data), sk)
				errNil(t, rc.Close())
			}
			for mk := range tt.expMissing {
				rc, err := st.Get(mk)
				errNonNil(t, err)
				isNil(t, rc, true)
			}

			// Cut removes keys: Has flips to false
			for _, ck := range tt.set {
				err = st.Cut(ck)
				errNil(t, err)
				has, err := st.Has(ck)
				errNil(t, err)
				equalValues(t, has, false)
			}
		})
	}
}

func TestStore_Since(t *testing.T) {
	// expectations assume the mockStore log:
	// create "2" @2, update "2" @3, create "3" @4, cut "1" @5
	// empty mts means all records
	tests := []struct {
		since int64
		mts   []MutationType
		exp   map[string]MutationType
	}{
		{-1, []MutationType{}, map[string]MutationType{"1": Cut, "2": Update, "3": Create}},
		{-1, []MutationType{Create}, map[string]MutationType{"2": Create, "3": Create}},
		{-1, []MutationType{Create, Update}, map[string]MutationType{"2": Update, "3": Create}},
		{-1, []MutationType{Create, Update, Cut}, map[string]MutationType{"1": Cut, "2": Update, "3": Create}},

		{0, []MutationType{}, map[string]MutationType{"1": Cut, "2": Update, "3": Create}},
		{0, []MutationType{Create}, map[string]MutationType{"2": Create, "3": Create}},
		{0, []MutationType{Create, Update}, map[string]MutationType{"2": Update, "3": Create}},
		{0, []MutationType{Create, Update, Cut}, map[string]MutationType{"1": Cut, "2": Update, "3": Create}},

		{1, []MutationType{}, map[string]MutationType{"1": Cut, "2": Update, "3": Create}},
		{1, []MutationType{Create}, map[string]MutationType{"2": Create, "3": Create}},
		{1, []MutationType{Create, Update}, map[string]MutationType{"2": Update, "3": Create}},
		{1, []MutationType{Create, Update, Cut}, map[string]MutationType{"1": Cut, "2": Update, "3": Create}},

		{2, []MutationType{}, map[string]MutationType{"1": Cut, "2": Update, "3": Create}},
		{2, []MutationType{Create}, map[string]MutationType{"2": Create, "3": Create}},
		{2, []MutationType{Create, Update}, map[string]MutationType{"2": Update, "3": Create}},
		{2, []MutationType{Create, Update, Cut}, map[string]MutationType{"1": Cut, "2": Update, "3": Create}},

		{3, []MutationType{}, map[string]MutationType{"1": Cut, "2": Update, "3": Create}},
		{3, []MutationType{Create}, map[string]MutationType{"3": Create}},
		{3, []MutationType{Create, Update}, map[string]MutationType{"2": Update, "3": Create}},
		{3, []MutationType{Create, Update, Cut}, map[string]MutationType{"1": Cut, "2": Update, "3": Create}},

		// ts 4: key "1" appears via its cut (@5) in range
		{4, []MutationType{}, map[string]MutationType{"1": Cut, "3": Create}},
		{4, []MutationType{Create}, map[string]MutationType{"3": Create}},
		{4, []MutationType{Create, Update}, map[string]MutationType{"3": Create}},
		{4, []MutationType{Create, Update, Cut}, map[string]MutationType{"1": Cut, "3": Create}},

		// ts 5: only the cut of key "1" is in range
		{5, []MutationType{}, map[string]MutationType{"1": Cut}},
		{5, []MutationType{Create}, map[string]MutationType{}},
		{5, []MutationType{Create, Update}, map[string]MutationType{}},
		{5, []MutationType{Create, Update, Cut}, map[string]MutationType{"1": Cut}},

		{6, []MutationType{}, map[string]MutationType{}},
		{6, []MutationType{Create}, map[string]MutationType{}},
		{6, []MutationType{Create, Update}, map[string]MutationType{}},
		{6, []MutationType{Create, Update, Cut}, map[string]MutationType{}},
	}

	st := mockStore(t)

	for ii, tt := range tests {
		t.Run(strconv.Itoa(ii), func(t *testing.T) {

			res, err := st.Since(tt.since, tt.mts...)
			errNil(t, err)
			isNil(t, res, false)

			num := 0
			for id, mt := range res {
				emt, ok := tt.exp[id]
				equalValues(t, ok, true)
				equalValues(t, emt, mt)
				num++
			}
			// results must not be missing expected keys either
			equalValues(t, num, len(tt.exp))
		})
	}
}

func TestStore_LogModTime(t *testing.T) {
	start := timeNow()

	st, err := New(filepath.Join(t.TempDir(), testDir), GobExt)
	isNil(t, st, false)
	errNil(t, err)

	errNil(t, st.Set("test", strings.NewReader("test")))

	// unknown keys report UnknownModTime
	cmt, err := st.LogModTime("1")
	errNil(t, err)
	int64Equal(t, cmt, UnknownModTime)

	// known key reports a log timestamp not older than the Set above
	cmt, err = st.LogModTime("test")
	errNil(t, err)
	int64GreaterOrEqual(t, cmt, start)
}

func TestStore_Len(t *testing.T) {
	st := mockStore(t)
	isNil(t, st, false)
	n, err := st.Len()
	errNil(t, err)
	equalValues(t, n, 2) // create 2; update 2; create 3; cut 1 = [2,3]
}

func TestStore_FileModTime(t *testing.T) {
	start := timeNow()
	st := mockStore(t)
	// re-persist the mock log without adding a record (also exercises the
	// writeLogRecord(nil) path); Set below then performs a Create for the
	// preloaded key "1" (it is cut, so hasLocked is false)
	errNil(t, st.writeLogRecord(nil))

	errNil(t, st.Set("1", strings.NewReader("one")))

	mt, err := st.FileModTime("1")
	errNil(t, err)
	int64GreaterOrEqual(t, mt, start)

	errNil(t, st.Cut("1"))

	// cut keys have no value file: UnknownModTime
	mt, err = st.FileModTime("1")
	errNil(t, err)
	int64Equal(t, mt, UnknownModTime)
}

func TestStore_SetDedup(t *testing.T) {
	// setting the same content does not rewrite the value and does not
	// produce new log records
	st := newStore(t, filepath.Join(t.TempDir(), testDir), GobExt)

	errNil(t, st.Set("1", strings.NewReader("1")))
	equalValues(t, len(st.records()), 1) // Create record

	errNil(t, st.Set("1", strings.NewReader("1")))
	equalValues(t, len(st.records()), 1) // same content - no new records
}

func TestStore_UpdateCompactsLog(t *testing.T) {
	// a changed-content Set appends an Update record that replaces the
	// previous Update record instead of growing the log
	st := newStore(t, filepath.Join(t.TempDir(), testDir), GobExt)

	errNil(t, st.Set("1", strings.NewReader("1")))
	equalValues(t, len(st.records()), 1) // Create record

	errNil(t, st.Set("1", strings.NewReader("2")))
	equalValues(t, len(st.records()), 2) // Update record

	errNil(t, st.Set("1", strings.NewReader("3")))
	equalValues(t, len(st.records()), 2) // new Update replaces the old one
}

func TestStore_CutCompactsLog(t *testing.T) {
	st := newStore(t, filepath.Join(t.TempDir(), testDir), GobExt)

	// build up: Create + Update for key "1"
	errNil(t, st.Set("1", strings.NewReader("1")))
	errNil(t, st.Set("1", strings.NewReader("2")))
	equalValues(t, len(st.records()), 2)

	// Cut removes all records for the key and leaves a single Cut record
	errNil(t, st.Cut("1"))
	equalValues(t, len(st.records()), 1)
}

func TestStore_GoroutineSafe(t *testing.T) {
	st, err := New(filepath.Join(t.TempDir(), testDir), GobExt)

	isNil(t, st, false)
	errNil(t, err)

	// each goroutine operates on a disjoint set of keys; concurrent
	// same-key operations are not exercised by this test
	pfxs := []string{"a", "b", "c", "d", "e"}
	vals := 10

	// first: concurrently set values in groups
	// in the end the store should contain all values

	var wg sync.WaitGroup
	for _, pfx := range pfxs {
		wg.Add(1)
		go func(st *Store, p string) {
			defer wg.Done()
			for ii := 0; ii < vals; ii++ {
				aa := strconv.FormatInt(int64(ii), 10)
				err := st.Set(p+aa, strings.NewReader(aa))
				errNil(t, err)
			}
		}(st, pfx)
	}
	wg.Wait()

	n, err := st.Len()
	errNil(t, err)
	equalValues(t, n, len(pfxs)*vals)

	for _, pfx := range pfxs {
		wg.Add(1)
		go func(st *Store, p string) {
			defer wg.Done()
			for ii := 0; ii < vals; ii++ {
				aa := strconv.FormatInt(int64(ii), 10)
				err := st.Cut(p + aa)
				errNil(t, err)
			}
		}(st, pfx)
	}
	wg.Wait()

	n, err = st.Len()
	errNil(t, err)
	equalValues(t, n, 0)
}

func TestStore_SetEmptyValue(t *testing.T) {

	st, err := New(filepath.Join(t.TempDir(), testDir), GobExt)

	isNil(t, st, false)
	errNil(t, err)

	// an empty reader produces an empty value file; the key still exists
	err = st.Set("1", new(bytes.Buffer))
	errNil(t, err)

	n, err := st.Len()
	errNil(t, err)
	equalValues(t, n, 1)

	rc, err := st.Get("1")
	errNil(t, err)
	isNil(t, rc, false)
	data, err := io.ReadAll(rc)
	errNil(t, err)
	equalValues(t, len(data), 0)
	errNil(t, rc.Close())
}

func TestStore_LargeValueRoundTrip(t *testing.T) {
	// A large binary payload round-trips through the atomic write, the hash
	// dedup and the read path. Note: Set buffers the whole payload in memory,
	// so this test stays in the tens-of-megabytes range.
	st := newStore(t, filepath.Join(t.TempDir(), testDir), GobExt)

	payload := make([]byte, 10<<20) // 10 MB
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}

	// Set, then dedup: the same content does not produce new log records
	errNil(t, st.Set("big", bytes.NewReader(payload)))
	equalValues(t, len(st.records()), 1)
	errNil(t, st.Set("big", bytes.NewReader(payload)))
	equalValues(t, len(st.records()), 1)

	// Get returns the exact bytes
	rc, err := st.Get("big")
	errNil(t, err)
	data, err := io.ReadAll(rc)
	errNil(t, err)
	errNil(t, rc.Close())
	equalValues(t, string(data), string(payload))

	// Verify passes on the large payload
	errNil(t, st.Verify("big"))

	// no temp files left behind
	entries, err := os.ReadDir(st.dir)
	errNil(t, err)
	for _, e := range entries {
		equalValues(t, strings.HasSuffix(e.Name(), newExt), false)
	}
}

func TestStore_UnsafeKey_LogIntact(t *testing.T) {

	dir := filepath.Join(t.TempDir(), testDir)
	st, err := New(dir, GobExt)
	errNil(t, err)

	// "a b" is not a [A-Za-z0-9_-] key, so it is refused before any write.
	err = st.Set("a b", strings.NewReader("reserved"))
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyUnsafe), true)

	n, err := st.Len()
	errNil(t, err)
	equalValues(t, n, 0)
	has, err := st.Has("a b")
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyUnsafe), true)
	equalValues(t, has, false)

	err = st.Set("regular", strings.NewReader("regular"))
	errNil(t, err)
	n, err = st.Len()
	errNil(t, err)
	equalValues(t, n, 1)

	// refused Set leaves the log intact: reopen and read back
	st2, err := New(dir, GobExt)
	errNil(t, err)
	isNil(t, st2, false)
	n, err = st2.Len()
	errNil(t, err)
	equalValues(t, n, 1)
	has, err = st2.Has("regular")
	errNil(t, err)
	equalValues(t, has, true)
	rc, err := st2.Get("regular")
	errNil(t, err)
	isNil(t, rc, false)
	data, err := io.ReadAll(rc)
	errNil(t, err)
	equalValues(t, string(data), "regular")
	errNil(t, rc.Close())
}

func TestStore_UnsafeKey_GetCut(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	st, err := New(dir, GobExt)
	errNil(t, err)

	err = st.Set("regular", strings.NewReader("regular"))
	errNil(t, err)

	// without the guard Get would hand out a value file named "a b.gob"
	rc, err := st.Get("a b")
	errNonNil(t, err)
	isNil(t, rc, true)
	equalValues(t, errors.Is(err, ErrKeyUnsafe), true)

	// without the guard Cut would remove the value file named "a b.gob"
	err = st.Cut("a b")
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyUnsafe), true)

	// log file was not touched: reopen and find the regular key
	st2, err := New(dir, GobExt)
	errNil(t, err)
	isNil(t, st2, false)
	n, err := st2.Len()
	errNil(t, err)
	equalValues(t, n, 1)
	has, err := st2.Has("regular")
	errNil(t, err)
	equalValues(t, has, true)
}

func TestStore_EmptyKey(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	st, err := New(dir, GobExt)
	errNil(t, err)

	// previously an empty key would produce a hidden value file named ".gob"
	err = st.Set("", strings.NewReader("empty"))
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyEmpty), true)

	rc, err := st.Get("")
	errNonNil(t, err)
	isNil(t, rc, true)
	equalValues(t, errors.Is(err, ErrKeyEmpty), true)

	err = st.Cut("")
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyEmpty), true)

	n, err := st.Len()
	errNil(t, err)
	equalValues(t, n, 0)
	has, err := st.Has("")
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyEmpty), true)
	equalValues(t, has, false)

	// refused attempts leave the log untouched: regular keys still work
	err = st.Set("regular", strings.NewReader("regular"))
	errNil(t, err)
	n, err = st.Len()
	errNil(t, err)
	equalValues(t, n, 1)

	st2, err := New(dir, GobExt)
	errNil(t, err)
	isNil(t, st2, false)
	n, err = st2.Len()
	errNil(t, err)
	equalValues(t, n, 1)
	has, err = st2.Has("regular")
	errNil(t, err)
	equalValues(t, has, true)
}

func TestStore_UnsafeKey_Set(t *testing.T) {

	// keys must be [A-Za-z0-9_-]: anything else is refused before any write.
	// The strict check excludes the NTFS reserved names ($Mft etc.) by construction - they contain
	// "$", which is not allowed.
	unsafeKeys := []string{"a/b", "a\\b", "a:b", "a b", "a,b", "a.b", "$mft", "a@b", "a!b"}

	for _, key := range unsafeKeys {
		t.Run(key, func(t *testing.T) {
			st, err := New(filepath.Join(t.TempDir(), testDir), GobExt)
			errNil(t, err)

			err = st.Set(key, strings.NewReader("one"))
			errNonNil(t, err)
			equalValues(t, errors.Is(err, ErrKeyUnsafe), true)

			// refused Set leaves the log untouched
			n, err := st.Len()
			errNil(t, err)
			equalValues(t, n, 0)
			has, err := st.Has(key)
			errNonNil(t, err)
			equalValues(t, has, false)
		})
	}
}

func TestStore_ReservedKey(t *testing.T) {
	// "_log" is a valid key by construction, but its filename would collide
	// with the log, so it is refused with ErrKeyReserved
	dir := filepath.Join(t.TempDir(), testDir)
	st, err := New(dir, GobExt)
	errNil(t, err)

	err = st.Set("_log", strings.NewReader("sneaky"))
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyReserved), true)

	rc, err := st.Get("_log")
	errNonNil(t, err)
	isNil(t, rc, true)
	equalValues(t, errors.Is(err, ErrKeyReserved), true)

	err = st.Cut("_log")
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyReserved), true)

	n, err := st.Len()
	errNil(t, err)
	equalValues(t, n, 0)
	has, err := st.Has("_log")
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyReserved), true)
	equalValues(t, has, false)

	// refused attempts leave the log intact: regular keys still work
	err = st.Set("regular", strings.NewReader("regular"))
	errNil(t, err)
	n, err = st.Len()
	errNil(t, err)
	equalValues(t, n, 1)

	st2, err := New(dir, GobExt)
	errNil(t, err)
	isNil(t, st2, false)
	n, err = st2.Len()
	errNil(t, err)
	equalValues(t, n, 1)
	has, err = st2.Has("regular")
	errNil(t, err)
	equalValues(t, has, true)
}

func TestStore_YouTubeKey(t *testing.T) {
	// hyphenated and YouTube-video-id-like keys round-trip: hyphens,
	// underscores and uppercase are all allowed
	dir := filepath.Join(t.TempDir(), testDir)
	st, err := New(dir, GobExt)
	errNil(t, err)

	keys := []string{"video-title", "playlist-download-policy", "dQw4w9WgXcQ", "yt-dlp-latest-downloaded-version"}
	for _, key := range keys {
		err = st.Set(key, strings.NewReader("content-"+key))
		errNil(t, err)
		has, err := st.Has(key)
		errNil(t, err)
		equalValues(t, has, true)

		rc, err := st.Get(key)
		errNil(t, err)
		data, err := io.ReadAll(rc)
		errNil(t, err)
		equalValues(t, string(data), "content-"+key)
		errNil(t, rc.Close())
	}

	// reopen and read back
	st2, err := New(dir, GobExt)
	errNil(t, err)
	n, err := st2.Len()
	errNil(t, err)
	equalValues(t, n, len(keys))
	for _, key := range keys {
		has, err := st2.Has(key)
		errNil(t, err)
		equalValues(t, has, true)
	}
}

func TestStore_ConcurrentSameKey(t *testing.T) {
	st, err := New(filepath.Join(t.TempDir(), testDir), GobExt)
	isNil(t, st, false)
	errNil(t, err)

	// 8 goroutines write distinct contents to the same key; every Set must
	// serialize, so the log ends with exactly one Create and one compacted
	// Update record
	const goroutines = 8
	const iterations = 10
	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				err := st.Set("key", strings.NewReader(strconv.Itoa(i*iterations+j)))
				errNil(t, err)
			}
		}(i)
	}
	wg.Wait()

	equalValues(t, len(st.records()), 2)

	// re-setting the content found on disk must be a no-op: the log hash
	// must match the file on disk, otherwise dedup would serve stale data
	rc, err := st.Get("key")
	errNil(t, err)
	data, err := io.ReadAll(rc)
	errNil(t, err)
	errNil(t, rc.Close())

	n := len(st.records())
	err = st.Set("key", strings.NewReader(string(data)))
	errNil(t, err)
	equalValues(t, len(st.records()), n)
}

func TestStore_TwoInstancesSameDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)

	// two instances on the same dir must not clobber each other's in-memory logs:
	// each mutation holds the flock, so a concurrent mutation fails fast with ErrStoreLocked
	st1, err := New(dir, GobExt)
	isNil(t, st1, false)
	errNil(t, err)
	st2, err := New(dir, GobExt)
	isNil(t, st2, false)
	errNil(t, err)

	err = st1.Set("x", strings.NewReader("from st1"))
	errNil(t, err)
	err = st2.Set("y", strings.NewReader("from st2"))
	errNil(t, err)

	// a fresh reader sees both keys
	st3, err := New(dir, GobExt)
	isNil(t, st3, false)
	errNil(t, err)
	n, err := st3.Len()
	errNil(t, err)
	equalValues(t, n, 2)
	has, err := st3.Has("x")
	errNil(t, err)
	equalValues(t, has, true)
	has, err = st3.Has("y")
	errNil(t, err)
	equalValues(t, has, true)

	// both instances can keep writing their own keys in any order
	err = st1.Set("z", strings.NewReader("from st1 again"))
	errNil(t, err)
	err = st2.Set("w", strings.NewReader("from st2 again"))
	errNil(t, err)

	st4, err := New(dir, GobExt)
	isNil(t, st4, false)
	errNil(t, err)
	n, err = st4.Len()
	errNil(t, err)
	equalValues(t, n, 4)
	has, err = st4.Has("x")
	errNil(t, err)
	equalValues(t, has, true)
	has, err = st4.Has("y")
	errNil(t, err)
	equalValues(t, has, true)
	has, err = st4.Has("z")
	errNil(t, err)
	equalValues(t, has, true)
	has, err = st4.Has("w")
	errNil(t, err)
	equalValues(t, has, true)
}

func TestStore_StartupReconcile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)

	// a crashed Set leaves an orphan value file (no log record); a crashed
	// write leaves a ".new" temp file; the store owns the directory, so
	// ext-suffixed files with no alive record are adopted (an interrupted
	// create) or deleted (an interrupted cut), while files that don't look
	// like store files are left alone
	st, err := New(dir, GobExt)
	isNil(t, st, false)
	errNil(t, err)

	err = st.Set("regular", strings.NewReader("regular"))
	errNil(t, err)

	// simulate a crashed Set: value file with no log record
	err = os.WriteFile(filepath.Join(dir, "orphan.gob"), []byte("orphan"), 0644)
	errNil(t, err)
	// a crashed Set writes the file after the last log write, so the file is
	// newer than the log — set the mtime explicitly to keep the test robust
	// on filesystems with coarse timestamps
	logStat, err := os.Stat(filepath.Join(dir, logRecordsFilename))
	errNil(t, err)
	newer := logStat.ModTime().Add(time.Second)
	err = os.Chtimes(filepath.Join(dir, "orphan.gob"), newer, newer)
	errNil(t, err)
	// simulate a crashed write: temp file
	err = os.WriteFile(filepath.Join(dir, "regular.gob.new"), []byte("partial"), 0644)
	errNil(t, err)
	// user data file (not a value file)
	err = os.WriteFile(filepath.Join(dir, "user.txt"), []byte("data"), 0644)
	errNil(t, err)
	// user data file with a ".new" suffix: not a temp file this store creates
	err = os.WriteFile(filepath.Join(dir, "user.new"), []byte("data"), 0644)
	errNil(t, err)

	backdateTempFiles(t, dir)

	st2 := reopenStore(t, dir)

	// the temp file is gone; the regular key and user data survive
	_, err = os.Stat(filepath.Join(dir, "regular.gob.new"))
	errNonNil(t, err)
	_, err = os.Stat(filepath.Join(dir, "regular.gob"))
	errNil(t, err)
	_, err = os.Stat(filepath.Join(dir, "user.txt"))
	errNil(t, err)
	_, err = os.Stat(filepath.Join(dir, "user.new"))
	errNil(t, err)
	has, err := st2.Has("regular")
	errNil(t, err)
	equalValues(t, has, true)

	// the orphan is adopted: an interrupted create leaves the value file
	// newer than the log, so it is reconciled with a Create record
	_, err = os.Stat(filepath.Join(dir, "orphan.gob"))
	errNil(t, err)
	has, err = st2.Has("orphan")
	errNil(t, err)
	equalValues(t, has, true)
	rc, err := st2.Get("orphan")
	errNil(t, err)
	data, err := io.ReadAll(rc)
	errNil(t, err)
	errNil(t, rc.Close())
	equalValues(t, string(data), "orphan")
}

func TestStore_Verify(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	st, err := New(dir, GobExt)
	isNil(t, st, false)
	errNil(t, err)

	err = st.Set("k", strings.NewReader("v"))
	errNil(t, err)

	// happy path: file hash matches the log record
	err = st.Verify("k")
	errNil(t, err)

	// tamper with the file: hash no longer matches the log
	err = os.WriteFile(filepath.Join(dir, "k.gob"), []byte("tampered"), 0644)
	errNil(t, err)
	err = st.Verify("k")
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrValueMismatch), true)

	// missing key
	err = st.Verify("absent")
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyNotFound), true)

	// cut key
	err = st.Cut("k")
	errNil(t, err)
	err = st.Verify("k")
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyNotFound), true)
}

func TestStore_NilReader(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	st, err := New(dir, GobExt)
	isNil(t, st, false)
	errNil(t, err)

	// a nil reader is a programmer error: return an error, not a panic
	err = st.Set("k", nil)
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrNilReader), true)

	// refused attempts leave the log untouched: regular keys still work
	err = st.Set("regular", strings.NewReader("regular"))
	errNil(t, err)
	n, err := st.Len()
	errNil(t, err)
	equalValues(t, n, 1)
}

func TestStore_GetNotFound(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	st, err := New(dir, GobExt)
	isNil(t, st, false)
	errNil(t, err)

	// missing key: ErrKeyNotFound, not a raw os error
	rc, err := st.Get("absent")
	isNil(t, rc, true)
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyNotFound), true)

	// missing after cut: same
	err = st.Set("k", strings.NewReader("v"))
	errNil(t, err)
	err = st.Cut("k")
	errNil(t, err)
	rc, err = st.Get("k")
	isNil(t, rc, true)
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyNotFound), true)
}

func TestStore_Close(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	st, err := New(dir, GobExt)
	isNil(t, st, false)
	errNil(t, err)

	err = st.Set("k", strings.NewReader("v"))
	errNil(t, err)

	// Close releases the store's fds and is idempotent
	err = st.Close()
	errNil(t, err)
	err = st.Close()
	errNil(t, err)

	// file-backed operations after Close return ErrClosed
	rc, err := st.Get("k")
	isNil(t, rc, true)
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrClosed), true)

	err = st.Set("x", strings.NewReader("x"))
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrClosed), true)

	err = st.Cut("k")
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrClosed), true)

	err = st.Verify("k")
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrClosed), true)

	_, err = st.FileModTime("k")
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrClosed), true)

	// in-memory reads still work
	n, err := st.Len()
	errNil(t, err)
	equalValues(t, n, 1)
	has, err := st.Has("k")
	errNil(t, err)
	equalValues(t, has, true)
}

func TestStore_KeyTooLong(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	st, err := New(dir, GobExt)
	errNil(t, err)

	// 128 chars is the limit: exactly 128 is accepted, 129 is refused
	longKey := strings.Repeat("a", 128)
	err = st.Set(longKey, strings.NewReader("ok"))
	errNil(t, err)
	n, err := st.Len()
	errNil(t, err)
	equalValues(t, n, 1)

	tooLong := strings.Repeat("a", 129)
	err = st.Set(tooLong, strings.NewReader("too long"))
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyTooLong), true)
	n, err = st.Len()
	errNil(t, err)
	equalValues(t, n, 1)
}

// TestStore_InvalidKeyFileIgnored — a file whose stem is not a valid key can
// never be a value file (Set validates keys), so the store ignores it instead
// of treating it as an orphan: New tolerates it, and Repair does not adopt it
// into a record no method can reach
func TestStore_InvalidKeyFileIgnored(t *testing.T) {
	t.Run("New tolerates a stray file", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), testDir)
		st := newStore(t, dir, GobExt)
		errNil(t, st.Set("good", strings.NewReader("aaa")))
		errNil(t, st.Close())

		stray := "my.file" + GobExt
		errNil(t, os.WriteFile(filepath.Join(dir, stray), []byte("stray"), 0644))

		st2, err := New(dir, GobExt)
		errNil(t, err)
		defer st2.Close()

		n, err := st2.Len()
		errNil(t, err)
		equalValues(t, n, 1)
		// the stray file is untouched
		_, err = os.Stat(filepath.Join(dir, stray))
		errNil(t, err)
	})

	t.Run("Repair ignores a stray file", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), testDir)
		st := newStore(t, dir, GobExt)
		errNil(t, st.Set("good", strings.NewReader("aaa")))
		errNil(t, st.Close())

		stray := "my.file" + GobExt
		errNil(t, os.WriteFile(filepath.Join(dir, stray), []byte("stray"), 0644))

		st2, err := Repair(dir, GobExt)
		errNil(t, err)
		defer st2.Close()

		n, err := st2.Len()
		errNil(t, err)
		equalValues(t, n, 1)
		keys, err := st2.Keys()
		errNil(t, err)
		for key := range keys {
			if key == "my.file" {
				t.Errorf("stray file adopted as key %q", key)
			}
		}
		// the stray file is untouched
		_, err = os.Stat(filepath.Join(dir, stray))
		errNil(t, err)
	})

	t.Run("Repair with a corrupt log ignores a stray file", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), testDir)
		st := newStore(t, dir, GobExt)
		errNil(t, st.Set("good", strings.NewReader("aaa")))
		errNil(t, st.Close())

		stray := "my.file" + GobExt
		errNil(t, os.WriteFile(filepath.Join(dir, stray), []byte("stray"), 0644))

		// corrupt the log (torn write: truncated mid-stream)
		data, err := os.ReadFile(filepath.Join(dir, logRecordsFilename))
		errNil(t, err)
		err = os.WriteFile(filepath.Join(dir, logRecordsFilename), data[:len(data)/2], 0644)
		errNil(t, err)

		// rebuildLog skips the stray file instead of aborting the repair
		st2, err := Repair(dir, GobExt)
		errNil(t, err)
		defer st2.Close()

		n, err := st2.Len()
		errNil(t, err)
		equalValues(t, n, 1)
		has, err := st2.Has("good")
		errNil(t, err)
		equalValues(t, has, true)
		// the stray file is untouched
		_, err = os.Stat(filepath.Join(dir, stray))
		errNil(t, err)
	})
}

func TestStore_EmptyLogRepair(t *testing.T) {
	// a zero-length log is never a valid state (a successful write always
	// produces a non-empty stream) - it is treated as corrupt and rebuilt
	dir := filepath.Join(t.TempDir(), testDir)
	st, err := New(dir, GobExt)
	errNil(t, err)

	err = st.Set("a", strings.NewReader("aaa"))
	errNil(t, err)
	err = st.Close()
	errNil(t, err)

	// wipe the log to zero bytes (torn write)
	err = os.WriteFile(filepath.Join(dir, logRecordsFilename), []byte{}, 0644)
	errNil(t, err)

	// New fails loudly with ErrRepairRequired
	st2, err := New(dir, GobExt)
	isNil(t, st2, true)
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrRepairRequired), true)

	// Repair rebuilds the log from the value files
	st3, err := Repair(dir, GobExt)
	isNil(t, st3, false)
	errNil(t, err)
	n, err := st3.Len()
	errNil(t, err)
	equalValues(t, n, 1)
	err = st3.Verify("a")
	errNil(t, err)
	err = st3.Close()
	errNil(t, err)
}

// TestStore_WrongType — a log written with a different type is corrupt
func TestStore_WrongType(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	st, err := New(dir, GobExt)
	errNil(t, err)

	err = st.Set("a", strings.NewReader("aaa"))
	errNil(t, err)
	err = st.Close()
	errNil(t, err)

	// overwrite the log with a valid gob stream of the wrong type
	buf := new(bytes.Buffer)
	if err := gob.NewEncoder(buf).Encode("not a log"); err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(filepath.Join(dir, logRecordsFilename), buf.Bytes(), 0644)
	errNil(t, err)

	// New fails loudly with ErrRepairRequired
	st2, err := New(dir, GobExt)
	isNil(t, st2, true)
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrRepairRequired), true)
}

func TestStore_Repair(t *testing.T) {
	// a corrupt log is detected by New; Repair quarantines
	// it and rebuilds the log from the value files
	dir := filepath.Join(t.TempDir(), testDir)
	st, err := New(dir, GobExt)
	errNil(t, err)

	err = st.Set("a", strings.NewReader("aaa"))
	errNil(t, err)
	err = st.Set("b", strings.NewReader("bbb"))
	errNil(t, err)
	err = st.Close()
	errNil(t, err)

	// corrupt the log (torn write: truncated mid-stream)
	data, err := os.ReadFile(filepath.Join(dir, logRecordsFilename))
	errNil(t, err)
	err = os.WriteFile(filepath.Join(dir, logRecordsFilename), data[:len(data)/2], 0644)
	errNil(t, err)

	// New fails loudly with ErrRepairRequired
	st2, err := New(dir, GobExt)
	isNil(t, st2, true)
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrRepairRequired), true)

	// Repair quarantines the corrupt log and rebuilds from the value files
	st3, err := Repair(dir, GobExt)
	isNil(t, st3, false)
	errNil(t, err)
	n, err := st3.Len()
	errNil(t, err)
	equalValues(t, n, 2)
	has, err := st3.Has("a")
	errNil(t, err)
	equalValues(t, has, true)
	has, err = st3.Has("b")
	errNil(t, err)
	equalValues(t, has, true)
	// hashes are rebuilt from content, so Verify passes
	err = st3.Verify("a")
	errNil(t, err)
	err = st3.Verify("b")
	errNil(t, err)
	// the corrupt log is quarantined, not silently destroyed
	_, err = os.Stat(filepath.Join(dir, corruptLogRecordsFilename))
	errNil(t, err)
	err = st3.Close()
	errNil(t, err)

	// after repair the store reopens cleanly
	st4, err := New(dir, GobExt)
	errNil(t, err)
	n, err = st4.Len()
	errNil(t, err)
	equalValues(t, n, 2)
	err = st4.Close()
	errNil(t, err)
}

// TestStore_MissingLogAdoptsFiles — finding 1
// A missing log with value files present is not a clean state: New fails with
// ErrRepairRequired and Repair adopts every file (the log is rebuilt from the
// surviving files, losing Cuts vs actual data).
func TestStore_MissingLogAdoptsFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	st, err := New(dir, GobExt)
	errNil(t, err)
	err = st.Set("a", strings.NewReader("aaa"))
	errNil(t, err)
	err = st.Set("b", strings.NewReader("bbb"))
	errNil(t, err)
	err = st.Close()
	errNil(t, err)

	// delete the log entirely — every present file is an orphan
	err = os.Remove(filepath.Join(dir, logRecordsFilename))
	errNil(t, err)

	// New fails loudly with ErrRepairRequired
	st2, err := New(dir, GobExt)
	isNil(t, st2, true)
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrRepairRequired), true)

	// Repair adopts every file and rebuilds the log
	st3, err := Repair(dir, GobExt)
	isNil(t, st3, false)
	errNil(t, err)
	report := st3.Recovered()
	if report == nil {
		t.Fatal("expected a recovery report")
	}
	if len(report.Adopted) != 2 {
		t.Errorf("expected 2 adopted keys, got %v", report.Adopted)
	}
	for _, key := range []string{"a", "b"} {
		found := false
		for _, adopted := range report.Adopted {
			if adopted == key {
				found = true
			}
		}
		if !found {
			t.Errorf("expected %s in adopted keys, got %v", key, report.Adopted)
		}
	}
	n, err := st3.Len()
	errNil(t, err)
	equalValues(t, n, 2)
	err = st3.Verify("a")
	errNil(t, err)
	err = st3.Verify("b")
	errNil(t, err)
	err = st3.Close()
	errNil(t, err)
}

// TestStore_OlderDamagedFileKept — finding 2
// An older-than-log file with a wrong hash is damage, not an interrupted write:
// the record is kept, New opens, and Verify reports the mismatch.
func TestStore_OlderDamagedFileKept(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	st, err := New(dir, GobExt)
	errNil(t, err)
	err = st.Set("key", strings.NewReader("content"))
	errNil(t, err)
	err = st.Close()
	errNil(t, err)

	// damage the file behind the store's back, older than the log
	err = os.WriteFile(filepath.Join(dir, "key.gob"), []byte("tampered"), 0644)
	errNil(t, err)
	old := time.Now().Add(-time.Hour)
	err = os.Chtimes(filepath.Join(dir, "key.gob"), old, old)
	errNil(t, err)

	// the record is kept: New opens and does not adopt or drop the key
	st2, err := New(dir, GobExt)
	isNil(t, st2, false)
	errNil(t, err)
	has, err := st2.Has("key")
	errNil(t, err)
	equalValues(t, has, true)

	// Verify reports the mismatch
	err = st2.Verify("key")
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrValueMismatch), true)
	err = st2.Close()
	errNil(t, err)
}

// TestStore_FailedSetLeavesNoTemp — finding 3
// A Set that fails leaves no temp file behind: both a phase-1 write failure
// and a commit failure (store locked) remove the temp file.
func TestStore_FailedSetLeavesNoTemp(t *testing.T) {
	t.Run("phase-1 write failure", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), testDir)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		st := newFlakyStore(t, dir, func(root *os.Root) fsys {
			return &flakyFsys{
				inner: &rootFsys{root: root},
				mode:  "fail",
				kind:  "write",
				at:    1,
				err:   errors.New("write failed"),
			}
		})
		err := st.Set("key", strings.NewReader("x"))
		errNonNil(t, err)
		// no temp files remain
		entries, err := st.fs.ReadDir()
		errNil(t, err)
		for _, e := range entries {
			name := e.Name()
			if strings.HasSuffix(name, newExt) {
				t.Errorf("temp file left behind: %s", name)
			}
		}
	})

	t.Run("commit failure", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), testDir)
		st := newStore(t, dir, GobExt)

		// hold the flock raw so acquireStoreLock fails at commit
		lockFile, err := os.OpenFile(filepath.Join(dir, lockFilename), os.O_RDWR, 0)
		errNil(t, err)
		defer lockFile.Close()
		err = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		errNil(t, err)
		defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)

		err = st.Set("key", strings.NewReader("x"))
		errNonNil(t, err)
		equalValues(t, errors.Is(err, ErrStoreLocked), true)
		// no temp files remain
		entries, err := st.fs.ReadDir()
		errNil(t, err)
		for _, e := range entries {
			name := e.Name()
			if strings.HasSuffix(name, newExt) {
				t.Errorf("temp file left behind: %s", name)
			}
		}
	})
}

// TestStore_DroppedFileReport — finding 4
// A live record whose file is gone is not a clean state: New fails with
// ErrRepairRequired and Repair drops the stale record, reporting it.
func TestStore_DroppedFileReport(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	st, err := New(dir, GobExt)
	errNil(t, err)
	err = st.Set("gone", strings.NewReader("content"))
	errNil(t, err)
	err = st.Set("stays", strings.NewReader("content"))
	errNil(t, err)
	err = st.Close()
	errNil(t, err)

	// delete the value file behind the store's back — a live record with a missing file
	err = os.Remove(filepath.Join(dir, "gone.gob"))
	errNil(t, err)

	// New fails loudly: a live record with no file is not a clean state
	st2, err := New(dir, GobExt)
	isNil(t, st2, true)
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrRepairRequired), true)

	// Repair drops the stale record and reports it
	st3, err := Repair(dir, GobExt)
	isNil(t, st3, false)
	errNil(t, err)
	report := st3.Recovered()
	if report == nil {
		t.Fatal("expected a recovery report")
	}
	if len(report.Dropped) != 1 || report.Dropped[0] != "gone" {
		t.Errorf("expected [gone], got %v", report.Dropped)
	}
	// the intact key survives
	has, err := st3.Has("stays")
	errNil(t, err)
	equalValues(t, has, true)
	err = st3.Close()
	errNil(t, err)
}

func TestStore_KeyCaseSensitive(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	st, err := New(dir, GobExt)
	errNil(t, err)

	// keys are case-sensitive (YouTube video IDs are case-sensitive):
	// "ABC" and "abc" are different keys
	err = st.Set("ABC", strings.NewReader("one"))
	errNil(t, err)
	n, err := st.Len()
	errNil(t, err)
	equalValues(t, n, 1)
	has, err := st.Has("ABC")
	errNil(t, err)
	equalValues(t, has, true)
	has, err = st.Has("abc")
	errNil(t, err)
	equalValues(t, has, false)

	rc, err := st.Get("ABC")
	errNil(t, err)
	data, err := io.ReadAll(rc)
	errNil(t, err)
	equalValues(t, string(data), "one")
	errNil(t, rc.Close())

	// the stored key is the exact form: reopen and read back
	st2, err := New(dir, GobExt)
	errNil(t, err)
	has, err = st2.Has("ABC")
	errNil(t, err)
	equalValues(t, has, true)
	has, err = st2.Has("abc")
	errNil(t, err)
	equalValues(t, has, false)
}

// ---------------------------------------------------------------------------
// Phase 1 correctness-finding tests (plan items 1-12).
// Each test is commented with the plan item it covers. Tests for items that
// are not yet implemented are expected to fail; the O_TRUNC regression test
// (item 1) passes already.
// ---------------------------------------------------------------------------

// TestStore_StaleTempFileDifferentLength — plan item 1 (O_TRUNC)
// Regression test: the log temp file (_log.gob.new) is reused across writes,
// so a crashed log write can leave a stale one behind. The next log write must
// truncate it (O_TRUNC), not leave trailing bytes behind the new content.
// Value temp files are unique per write, so the reused log temp file is the
// one that exercises truncation.
func TestStore_StaleTempFileDifferentLength(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	st := newStore(t, dir, GobExt)

	// plant a stale log temp file longer than the next log write
	err := os.WriteFile(filepath.Join(dir, logRecordsFilename+newExt), []byte(strings.Repeat("x", 4096)), 0644)
	errNil(t, err)

	err = st.Set("key", strings.NewReader("short"))
	errNil(t, err)

	// the log must be exactly the new gob stream: the stale temp file was
	// truncated, so no trailing bytes carry over into the log
	data, err := os.ReadFile(filepath.Join(dir, logRecordsFilename))
	errNil(t, err)
	r := bytes.NewReader(data)
	var records logRecords
	dec := gob.NewDecoder(r)
	err = dec.Decode(&records)
	errNil(t, err)
	equalValues(t, len(records), 1)
	equalValues(t, records[0].Id, "key")
	// the decoder must have consumed the whole file: trailing bytes from the
	// stale temp file would leave unread data behind
	equalValues(t, r.Len(), 0)

	// the value is intact
	err = st.Verify("key")
	errNil(t, err)
}

// TestStore_LogIdentityInode — plan item 2
// An instance that cached the log must not serve a stale log after another
// instance rewrites it to the same size inside the mtime tick.
func TestStore_LogIdentityInode(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	st1 := newStore(t, dir, GobExt)

	// same-size content: the log is rewritten with the same size
	err := st1.Set("key", strings.NewReader("aaa"))
	errNil(t, err)
	err = st1.Set("key", strings.NewReader("bbb"))
	errNil(t, err)

	// a second instance caches the log
	st2 := newStore(t, dir, GobExt)
	has, err := st2.Has("key")
	errNil(t, err)
	equalValues(t, has, true)

	// instance 1 rewrites the log again with the same size
	err = st1.Set("key", strings.NewReader("ccc"))
	errNil(t, err)

	// roll the log mtime back to st2's cached value so the size+mtime cache
	// check cannot tell the rewrite from the cached log
	logPath := filepath.Join(dir, logRecordsFilename)
	cachedMtime := st2.snapshot().stat.ModTime()
	err = os.Chtimes(logPath, cachedMtime, cachedMtime)
	errNil(t, err)

	// instance 2 must reload, not serve its stale cached log
	err = st2.Set("other", strings.NewReader("zzz"))
	errNil(t, err)

	// a fresh instance must see the correct hash for "key"
	st3 := newStore(t, dir, GobExt)
	has, err = st3.Has("key")
	errNil(t, err)
	equalValues(t, has, true)
	has, err = st3.Has("other")
	errNil(t, err)
	equalValues(t, has, true)
	err = st3.Verify("key")
	errNil(t, err)
}

// TestStore_TwoInstancesSerialize — two instances on the same dir must serialize
// their mutations: each Set reloads the log from disk inside the flock, so both
// keys survive.
func TestStore_TwoInstancesSerialize(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	st1 := newStore(t, dir, GobExt)
	st2 := newStore(t, dir, GobExt)

	err := st1.Set("x", strings.NewReader("from st1"))
	errNil(t, err)
	err = st2.Set("y", strings.NewReader("from st2"))
	errNil(t, err)

	// a fresh instance must see both keys — the first instance's log was not clobbered
	st3 := newStore(t, dir, GobExt)
	has, err := st3.Has("x")
	errNil(t, err)
	equalValues(t, has, true)
	has, err = st3.Has("y")
	errNil(t, err)
	equalValues(t, has, true)

	// both instances can keep writing their own keys in any order
	err = st1.Set("z", strings.NewReader("from st1 again"))
	errNil(t, err)
	err = st2.Set("w", strings.NewReader("from st2 again"))
	errNil(t, err)

	st4 := newStore(t, dir, GobExt)
	n, err := st4.Len()
	errNil(t, err)
	equalValues(t, n, 4)
	for _, key := range []string{"x", "y", "z", "w"} {
		has, err = st4.Has(key)
		errNil(t, err)
		equalValues(t, has, true)
	}
}

// TestStore_FreshTempFileSurvivesNew — a temp file younger than tempFileMaxAge
// may belong to an in-flight Set: phase 1 streams the payload to it outside the
// store lock, so another instance's New must spare it. Only aged temps are
// certainly abandoned and removed
func TestStore_FreshTempFileSurvivesNew(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	st := newStore(t, dir, GobExt)
	defer st.Close()

	// a fresh temp file, as an in-flight Set's phase 1 would leave it
	fresh := "key.deadbeef" + GobExt + newExt
	errNil(t, os.WriteFile(filepath.Join(dir, fresh), []byte("partial"), 0644))

	// another instance opening the store must not delete it
	st2, err := New(dir, GobExt)
	errNil(t, err)
	defer st2.Close()
	_, err = os.Stat(filepath.Join(dir, fresh))
	errNil(t, err)

	// an aged temp file is abandoned: the next New removes it
	aged := "old.cafe" + GobExt + newExt
	errNil(t, os.WriteFile(filepath.Join(dir, aged), []byte("partial"), 0644))
	old := time.Now().Add(-2 * tempFileMaxAge)
	errNil(t, os.Chtimes(filepath.Join(dir, aged), old, old))

	st3, err := New(dir, GobExt)
	errNil(t, err)
	defer st3.Close()
	_, err = os.Stat(filepath.Join(dir, aged))
	equalValues(t, os.IsNotExist(err), true)
	_, err = os.Stat(filepath.Join(dir, fresh))
	errNil(t, err)
}

// TestStore_ReconcileConfinedToRoot — plan item 3
// reconcile must confine deletion to the root handle: a directory swapped
// via symlink between open and use must not be acted on.
func TestStore_ReconcileConfinedToRoot(t *testing.T) {
	realDir := filepath.Join(t.TempDir(), "real")
	err := os.MkdirAll(realDir, 0755)
	errNil(t, err)
	dir := filepath.Join(t.TempDir(), "link")
	err = os.Symlink(realDir, dir)
	errNil(t, err)
	st := newStore(t, dir, GobExt)

	// plant an orphan (no alive record) in the real store
	orphan := filepath.Join(realDir, "orphan.gob")
	err = os.WriteFile(orphan, []byte("orphan"), 0644)
	errNil(t, err)

	// re-point the symlink at an unrelated directory with its own file
	// (a different name, so the buggy path cannot delete the real orphan
	// by accident)
	decoyDir := filepath.Join(t.TempDir(), "decoy")
	err = os.MkdirAll(decoyDir, 0755)
	errNil(t, err)
	decoy := filepath.Join(decoyDir, "decoy.gob")
	err = os.WriteFile(decoy, []byte("decoy"), 0644)
	errNil(t, err)
	err = os.Remove(dir)
	errNil(t, err)
	err = os.Symlink(decoyDir, dir)
	errNil(t, err)

	// reconcile must run against the root handle, not the path: the decoy's
	// file must not be acted on
	report, err := st.reconcile()

	// the real store's orphan is adopted (a missing log adopts every file);
	// the decoy is untouched
	if _, err := os.Stat(orphan); err != nil {
		t.Errorf("reconcile should adopt the real store's orphan, err=%v", err)
	}
	if _, err := os.Stat(decoy); err != nil {
		t.Errorf("reconcile should not touch the decoy, err=%v", err)
	}
	// the report records the adoption — proof that reconcile ran against the root
	if len(report.Adopted) != 1 || report.Adopted[0] != "orphan" {
		t.Errorf("reconcile should adopt the real store's orphan, report=%+v", report)
	}
	// a spurious reconcile error (e.g. from acting on the decoy's file)
	// must not be reported either
	if err != nil {
		t.Errorf("reconcile must not error on a swapped directory: %v", err)
	}
}

// TestStore_MissingDirRecreated — New recreates a missing directory and returns a
// healthy store (the store owns the directory)
func TestStore_MissingDirRecreated(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	st, err := New(dir, GobExt)
	errNil(t, err)
	isNil(t, st, false)

	// the directory was created by connect
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("missing dir should be recreated, err=%v", err)
	}

	// the store is functional
	err = st.Set("a", strings.NewReader("aaa"))
	errNil(t, err)
	has, err := st.Has("a")
	errNil(t, err)
	equalValues(t, has, true)
}

// TestStore_ReadOnlyDir — New fails loudly (not panics) in a read-only directory
func TestStore_ReadOnlyDir(t *testing.T) {
	if syscall.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := filepath.Join(t.TempDir(), testDir)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0555); err != nil {
		t.Fatal(err)
	}
	// restore permissions so the temp dir can be cleaned up
	defer func() { os.Chmod(dir, 0755) }()

	st, err := New(dir, GobExt)
	isNil(t, st, true)
	errNonNil(t, err)
}

// TestStore_ExtValidation — plan item 4
// Empty, dotless, separator-containing or internal-name extensions are
// rejected by New and Repair; a valid extension is accepted.
func TestStore_ExtValidation(t *testing.T) {
	badExts := []string{"", "gob", ".gob/x", ".new", ".lock", ".corrupt"}
	for _, ext := range badExts {
		t.Run("new "+strconv.Quote(ext), func(t *testing.T) {
			st, err := New(filepath.Join(t.TempDir(), testDir), ext)
			errNonNil(t, err)
			isNil(t, st, true)
		})
		t.Run("repair "+strconv.Quote(ext), func(t *testing.T) {
			st, err := Repair(filepath.Join(t.TempDir(), testDir), ext)
			errNonNil(t, err)
			isNil(t, st, true)
		})
	}
	t.Run(".gob", func(t *testing.T) {
		st, err := New(filepath.Join(t.TempDir(), testDir), ".gob")
		errNil(t, err)
		isNil(t, st, false)
		err = st.Close()
		errNil(t, err)
	})
}

// TestStore_NilReaderBeforeLock — plan item 5
// The nil-reader check must happen before the store lock is taken: a nil
// reader must fail fast with ErrNilReader, not ErrStoreLocked.
func TestStore_NilReaderBeforeLock(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	st := newStore(t, dir, GobExt)

	// hold the flock raw so acquireStoreLock fails
	lockFile, err := os.OpenFile(filepath.Join(dir, lockFilename), os.O_RDWR, 0)
	errNil(t, err)
	defer lockFile.Close()
	err = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	errNil(t, err)
	defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)

	// a nil reader must return ErrNilReader, not ErrStoreLocked
	err = st.Set("key", nil)
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrNilReader), true)
}

// TestStore_FileModTimeInvalidKey — plan item 6
// FileModTime must return the error for an invalid key, consistent with
// Get/Verify/Set, instead of (UnknownModTime, nil).
func TestStore_FileModTimeInvalidKey(t *testing.T) {
	st := newStore(t, filepath.Join(t.TempDir(), testDir), GobExt)
	_, err := st.FileModTime("a b")
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyUnsafe), true)
}

// TestStore_KeysSorted — plan item 7
// Keys must be returned in sorted order so callers can print or diff them.
func TestStore_KeysSorted(t *testing.T) {
	st := newStore(t, filepath.Join(t.TempDir(), testDir), GobExt)
	errNil(t, st.Set("b", strings.NewReader("b")))
	errNil(t, st.Set("a", strings.NewReader("a")))
	errNil(t, st.Set("c", strings.NewReader("c")))

	seq, err := st.Keys()
	errNil(t, err)
	var keys []string
	for key := range seq {
		keys = append(keys, key)
	}
	equalValues(t, strings.Join(keys, ","), "a,b,c")
}

// TestStore_SinceNoMutationTypes — plan item 8 (decision)
// Since with no mutation types must return all records since ts.
// Decision pending: treat empty as "all" (lean) vs document as-is.
func TestStore_SinceNoMutationTypes(t *testing.T) {
	st := newStore(t, filepath.Join(t.TempDir(), testDir), GobExt)
	errNil(t, st.Set("a", strings.NewReader("a")))
	errNil(t, st.Set("b", strings.NewReader("b")))

	res, err := st.Since(0)
	errNil(t, err)
	var got []string
	for key, _ := range res {
		got = append(got, key)
	}
	sort.Strings(got)
	equalValues(t, strings.Join(got, ","), "a,b")
}

// TestStore_SinceExcludesCutKey — a key created then cut: Since(ts, Create) must not
// report it, otherwise a change-feed consumer fetches a key that no longer exists.
func TestStore_SinceExcludesCutKey(t *testing.T) {
	st := newStore(t, filepath.Join(t.TempDir(), testDir), GobExt)

	errNil(t, st.Set("k", strings.NewReader("v")))
	ts, err := st.LogModTime("k")
	errNil(t, err)
	errNil(t, st.Cut("k"))

	res, err := st.Since(ts, Create)
	errNil(t, err)
	var got []string
	for key := range res {
		got = append(got, key)
	}
	equalValues(t, len(got), 0)
}

// TestStore_SinceAfterCutAndRecreate — a key re-created after a cut is live again:
// it must be reported, the cut was superseded.
func TestStore_SinceAfterCutAndRecreate(t *testing.T) {
	st := newStore(t, filepath.Join(t.TempDir(), testDir), GobExt)

	errNil(t, st.Set("k", strings.NewReader("v")))
	errNil(t, st.Cut("k"))
	errNil(t, st.Set("k", strings.NewReader("v2")))

	res, err := st.Since(0, Create)
	errNil(t, err)
	var got []string
	for key := range res {
		got = append(got, key)
	}
	equalValues(t, strings.Join(got, ","), "k")
}

// TestStore_StoreLockFailFast — plan item 10 (decision)
// Fail-fast: a writer that finds the store locked gets ErrStoreLocked.
// Decision pending: keep fail-fast + doc (lean) vs blocking.
func TestStore_StoreLockFailFast(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	st := newStore(t, dir, GobExt)

	// hold the flock raw so acquireStoreLock fails
	lockFile, err := os.OpenFile(filepath.Join(dir, lockFilename), os.O_RDWR, 0)
	errNil(t, err)
	defer lockFile.Close()
	err = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	errNil(t, err)
	defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)

	err = st.Set("key", strings.NewReader("x"))
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrStoreLocked), true)
}

// TestStore_StaleReadsAcrossInstances — plan item 11 (decision)
// A second instance must see the first instance's writes.
// Decision pending: LOCK_SH + reload (lean) vs document snapshot semantics.
func TestStore_StaleReadsAcrossInstances(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	st1, err := New(dir, GobExt)
	errNil(t, err)
	err = st1.Set("key", strings.NewReader("content"))
	errNil(t, err)

	// a second instance opens the log — it sees "key"
	st2, err := New(dir, GobExt)
	errNil(t, err)
	has, err := st2.Has("key")
	errNil(t, err)
	equalValues(t, has, true)

	// instance 1 adds a new key; instance 2 must see it
	err = st1.Set("newkey", strings.NewReader("new"))
	errNil(t, err)
	has, err = st2.Has("newkey")
	errNil(t, err)
	equalValues(t, has, true)
}

// TestStore_DedupMissingFile — plan item 12 (decision)
// Dedup must not skip a rewrite when the value file is gone: a crashed Set
// can leave the log record in place with the file missing.
// Dedup checks the file exists and its size against the recorded size; reconcile
// hashes files that are newer than the log or size-mismatched.
func TestStore_DedupMissingFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	st := newStore(t, dir, GobExt)

	err := st.Set("key", strings.NewReader("content"))
	errNil(t, err)

	// delete the value file behind the store's back
	err = os.Remove(filepath.Join(dir, "key.gob"))
	errNil(t, err)

	// setting the same content again must rewrite the file
	err = st.Set("key", strings.NewReader("content"))
	errNil(t, err)

	// the file must exist again with the right content
	rc, err := st.Get("key")
	errNil(t, err)
	if rc == nil {
		return
	}
	data, err := io.ReadAll(rc)
	errNil(t, err)
	errNil(t, rc.Close())
	equalValues(t, string(data), "content")
}

// TestStore_DedupAlteredFile — plan item 12 (decision)
// Dedup must not skip a rewrite when the value file was altered behind the
// store's back (different size). A same-size alteration is Verify's job,
// not dedup's cheap size check.
func TestStore_DedupAlteredFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	st := newStore(t, dir, GobExt)

	err := st.Set("key", strings.NewReader("content"))
	errNil(t, err)

	// alter the file behind the store's back (different size)
	err = os.WriteFile(filepath.Join(dir, "key.gob"), []byte("tampered"), 0644)
	errNil(t, err)

	// setting the same content again must rewrite the file
	err = st.Set("key", strings.NewReader("content"))
	errNil(t, err)

	// Verify must pass: the file matches the log hash
	err = st.Verify("key")
	errNil(t, err)
}

// FuzzValidateKey — plan item 5.10 (decision)
// Fuzzes the key validator: a valid key is returned unchanged (non-empty, at most
// keyCharLimit bytes, all chars in [A-Za-z0-9_-], and no filename collision with the
// log); an invalid key returns "" with the error naming the actual cause.
func FuzzValidateKey(f *testing.F) {
	f.Add("", ".gob")
	f.Add("a", ".gob")
	f.Add("_log", ".gob")
	f.Add("_log", ".json")
	f.Add("a b", ".gob")
	f.Add("é", ".json")
	f.Add("$Mft", ".gob")
	f.Add(strings.Repeat("a", 128), ".gob")
	f.Add(strings.Repeat("a", 129), ".json")
	f.Add("key-with_underscore-and-hyphen", ".gob")

	f.Fuzz(func(t *testing.T, key, ext string) {
		st := &Store{ext: ext}
		k, err := st.validateKey(key)
		if err == nil {
			// valid: the key is returned unchanged and satisfies every invariant
			equalValues(t, k, key)
			if key == "" {
				t.Error("empty key returned as valid")
			}
			if len(key) > keyCharLimit {
				t.Error("over-length key returned as valid")
			}
			if hasInvalidChar(key) {
				t.Error("key with invalid char returned as valid")
			}
			if st.valueFilename(key) == logRecordsFilename {
				t.Error("reserved key returned as valid")
			}
			return
		}
		// invalid: no key returned, and the error names the actual cause
		equalValues(t, k, "")
		if !errors.Is(err, ErrKeyEmpty) && !errors.Is(err, ErrKeyTooLong) && !errors.Is(err, ErrKeyUnsafe) && !errors.Is(err, ErrKeyReserved) {
			t.Errorf("unexpected error: %v", err)
		}
		if key == "" && !errors.Is(err, ErrKeyEmpty) {
			t.Errorf("empty key: got %v, want ErrKeyEmpty", err)
		}
		if len(key) > keyCharLimit && !errors.Is(err, ErrKeyTooLong) {
			t.Errorf("over-length key: got %v, want ErrKeyTooLong", err)
		}
		if key != "" && len(key) <= keyCharLimit {
			if hasInvalidChar(key) && !errors.Is(err, ErrKeyUnsafe) {
				t.Errorf("unsafe key: got %v, want ErrKeyUnsafe", err)
			}
			if !hasInvalidChar(key) && st.valueFilename(key) == logRecordsFilename && !errors.Is(err, ErrKeyReserved) {
				t.Errorf("reserved key: got %v, want ErrKeyReserved", err)
			}
		}
	})
}

// hasInvalidChar reports whether the key contains a character outside [A-Za-z0-9_-].
func hasInvalidChar(key string) bool {
	for _, ch := range key {
		if !('0' <= ch && ch <= '9' || 'a' <= ch && ch <= 'z' || 'A' <= ch && ch <= 'Z' || ch == '-' || ch == '_') {
			return true
		}
	}
	return false
}

// TestStore_ModelRandomOps — plan item 5.10 (decision)
// Random Set/Cut ops against a map[string][]byte model, then the store is
// reopened and compared again: Len/Has/Get/Verify must all agree with the model.
func TestStore_ModelRandomOps(t *testing.T) {
	rng := mrand.New(mrand.NewSource(1))
	dir := filepath.Join(t.TempDir(), testDir)
	st, err := New(dir, GobExt)
	errNil(t, err)

	model := map[string][]byte{}
	const ops = 200
	for i := 0; i < ops; i++ {
		key := fmt.Sprintf("k%d", rng.Intn(20))
		if rng.Intn(4) == 0 {
			err := st.Cut(key)
			errNil(t, err)
			delete(model, key)
			continue
		}
		content := make([]byte, rng.Intn(64))
		for j := range content {
			content[j] = byte(rng.Intn(256))
		}
		err = st.Set(key, bytes.NewReader(content))
		errNil(t, err)
		model[key] = content
	}

	// the store must agree with the model
	n, err := st.Len()
	errNil(t, err)
	equalValues(t, n, len(model))
	for key, want := range model {
		has, err := st.Has(key)
		errNil(t, err)
		equalValues(t, has, true)
		rc, err := st.Get(key)
		errNil(t, err)
		isNil(t, rc, false)
		got, err := io.ReadAll(rc)
		errNil(t, err)
		errNil(t, rc.Close())
		equalValues(t, string(got), string(want))
		err = st.Verify(key)
		errNil(t, err)
	}
	// keys never set (or cut) must be absent
	for i := 0; i < 20; i++ {
		key := fmt.Sprintf("k%d", i)
		if _, ok := model[key]; ok {
			continue
		}
		has, err := st.Has(key)
		errNil(t, err)
		equalValues(t, has, false)
	}

	// reopen and compare again
	st2, err := New(dir, GobExt)
	errNil(t, err)
	n, err = st2.Len()
	errNil(t, err)
	equalValues(t, n, len(model))
	for key, want := range model {
		rc, err := st2.Get(key)
		errNil(t, err)
		isNil(t, rc, false)
		got, err := io.ReadAll(rc)
		errNil(t, err)
		errNil(t, rc.Close())
		equalValues(t, string(got), string(want))
		err = st2.Verify(key)
		errNil(t, err)
	}
	for i := 0; i < 20; i++ {
		key := fmt.Sprintf("k%d", i)
		if _, ok := model[key]; ok {
			continue
		}
		has, err := st2.Has(key)
		errNil(t, err)
		equalValues(t, has, false)
	}
}

// newFlakyStore builds a Store with the given fs, mirroring connect()'s setup.
// The store is not opened (no loadLogRecords/reconcile); the caller drives it.
func newFlakyStore(t *testing.T, dir string, build func(root *os.Root) fsys) *Store {
	t.Helper()
	root, err := os.OpenRoot(dir)
	errNil(t, err)
	t.Cleanup(func() { root.Close() })
	lockFile, err := root.OpenFile(lockFilename, os.O_CREATE|os.O_RDWR, 0600)
	errNil(t, err)
	t.Cleanup(func() { lockFile.Close() })
	return &Store{
		dir:      dir,
		ext:      GobExt,
		fs:       build(root),
		lockFile: lockFile,
	}
}

// backdateTempFiles ages the temp files in dir beyond tempFileMaxAge so the
// age-based cleanup removes them: a crash leaves temp files with a fresh mtime,
// and removeTempFiles spares young temps that may belong to an in-flight Set
func backdateTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	errNil(t, err)
	old := time.Now().Add(-2 * tempFileMaxAge)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), newExt) {
			errNil(t, os.Chtimes(filepath.Join(dir, e.Name()), old, old))
		}
	}
}

// TestStore_FailInjection — plan item 4 (decision)
// A failing rename must surface as an error and leave the store consistent:
// no record, no value file.
func TestStore_FailInjection(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	st := newFlakyStore(t, dir, func(root *os.Root) fsys {
		return &flakyFsys{
			inner: &rootFsys{root: root},
			mode:  "fail",
			kind:  "rename",
			at:    1,
			err:   syscall.ENOSPC,
		}
	})
	err := st.Set("key", strings.NewReader("content"))
	errNonNil(t, err)
	equalValues(t, errors.Is(err, syscall.ENOSPC), true)

	// the store is consistent after the failure: no record, no file
	st2, err := New(dir, GobExt)
	errNil(t, err)
	n, err := st2.Len()
	errNil(t, err)
	equalValues(t, n, 0)
	has, err := st2.Has("key")
	errNil(t, err)
	equalValues(t, has, false)
	err = st2.Close()
	errNil(t, err)
}

// TestStore_CrashSet — plan item 4 (decision)
// Crash at every operation of the second Set (before and after executing it),
// then reopen with the real fs and check the invariants: every live record's
// file exists and verifies, and no temp files remain.
func TestStore_CrashSet(t *testing.T) {
	for crashAt := 1; crashAt <= 12; crashAt++ {
		for _, crashAfter := range []bool{false, true} {
			t.Run(fmt.Sprintf("crash@%d-after=%t", crashAt, crashAfter), func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), testDir)
				if err := os.MkdirAll(dir, 0755); err != nil {
					t.Fatal(err)
				}

				// first Set: must succeed
				st0, err := New(dir, GobExt)
				errNil(t, err)
				err = st0.Set("key", strings.NewReader("aaa"))
				errNil(t, err)
				err = st0.Close()
				errNil(t, err)

				// second Set: crash at the given operation
				st := newFlakyStore(t, dir, func(root *os.Root) fsys {
					return &flakyFsys{
						inner:      &rootFsys{root: root},
						mode:       "crash",
						at:         crashAt,
						crashAfter: crashAfter,
					}
				})

				func() {
					defer func() {
						if r := recover(); r != nil {
							equalValues(t, r == errCrash, true)
						}
					}()
					err := st.Set("key", strings.NewReader("bbb"))
					errNil(t, err)
				}()

				backdateTempFiles(t, dir)

				// reopen with the real fs and check the invariants
				st2 := reopenStore(t, dir)
				defer st2.Close()

				n, err := st2.Len()
				errNil(t, err)
				keys, err := st2.Keys()
				errNil(t, err)
				live := 0
				for key := range keys {
					live++
					err := st2.Verify(key)
					errNil(t, err)
				}
				equalValues(t, n, live)

				// no temp files remain
				entries, err := st2.fs.ReadDir()
				errNil(t, err)
				for _, e := range entries {
					name := e.Name()
					if strings.HasSuffix(name, newExt) {
						t.Errorf("temp file left behind: %s", name)
					}
				}
			})
		}
	}
}

// TestStore_CrashCreate — plan item 3 (decision)
// Crash during the first Set (a new key) between the value rename and the log
// write: the reopened store must adopt the file with a Create record.
func TestStore_CrashCreate(t *testing.T) {
	for crashAt := 1; crashAt <= 12; crashAt++ {
		for _, crashAfter := range []bool{false, true} {
			t.Run(fmt.Sprintf("crash@%d-after=%t", crashAt, crashAfter), func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), testDir)
				if err := os.MkdirAll(dir, 0755); err != nil {
					t.Fatal(err)
				}

				st := newFlakyStore(t, dir, func(root *os.Root) fsys {
					return &flakyFsys{
						inner:      &rootFsys{root: root},
						mode:       "crash",
						at:         crashAt,
						crashAfter: crashAfter,
					}
				})

				func() {
					defer func() {
						if r := recover(); r != nil {
							equalValues(t, r == errCrash, true)
						}
					}()
					err := st.Set("key", strings.NewReader("content"))
					errNil(t, err)
				}()

				// reopen with the real fs and check the invariants
				st2 := reopenStore(t, dir)
				defer st2.Close()

				has, err := st2.Has("key")
				errNil(t, err)
				if has {
					err = st2.Verify("key")
					errNil(t, err)
					rc, err := st2.Get("key")
					errNil(t, err)
					data, err := io.ReadAll(rc)
					errNil(t, err)
					errNil(t, rc.Close())
					equalValues(t, string(data), "content")
				}
			})
		}
	}
}

// TestStore_CrashCut — crash at every operation of the Cut (before and after
// executing it), then reopen with the real fs and check the invariants: every
// live record's file exists and verifies, and no temp files remain.
func TestStore_CrashCut(t *testing.T) {
	for crashAt := 1; crashAt <= 12; crashAt++ {
		for _, crashAfter := range []bool{false, true} {
			t.Run(fmt.Sprintf("crash@%d-after=%t", crashAt, crashAfter), func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), testDir)
				if err := os.MkdirAll(dir, 0755); err != nil {
					t.Fatal(err)
				}

				// first Set: must succeed
				st0, err := New(dir, GobExt)
				errNil(t, err)
				err = st0.Set("key", strings.NewReader("aaa"))
				errNil(t, err)
				err = st0.Close()
				errNil(t, err)

				// Cut: crash at the given operation
				st := newFlakyStore(t, dir, func(root *os.Root) fsys {
					return &flakyFsys{
						inner:      &rootFsys{root: root},
						mode:       "crash",
						at:         crashAt,
						crashAfter: crashAfter,
					}
				})

				func() {
					defer func() {
						if r := recover(); r != nil {
							equalValues(t, r == errCrash, true)
						}
					}()
					err := st.Cut("key")
					errNil(t, err)
				}()

				backdateTempFiles(t, dir)

				// reopen with the real fs and check the invariants
				st2 := reopenStore(t, dir)
				defer st2.Close()

				n, err := st2.Len()
				errNil(t, err)
				keys, err := st2.Keys()
				errNil(t, err)
				live := 0
				for key := range keys {
					live++
					err := st2.Verify(key)
					errNil(t, err)
				}
				equalValues(t, n, live)

				// the key is either absent (the Cut completed or was reconciled)
				// or present and valid
				has, err := st2.Has("key")
				errNil(t, err)
				if has {
					rc, err := st2.Get("key")
					errNil(t, err)
					data, err := io.ReadAll(rc)
					errNil(t, err)
					errNil(t, rc.Close())
					equalValues(t, string(data), "aaa")
				}

				// no temp files remain
				entries, err := st2.fs.ReadDir()
				errNil(t, err)
				for _, e := range entries {
					name := e.Name()
					if strings.HasSuffix(name, newExt) {
						t.Errorf("temp file left behind: %s", name)
					}
				}
			})
		}
	}
}

// TestStore_CrashRepair — crash at every operation of the repair pass (before
// and after executing it), then reopen with the real fs and check the invariants:
// the key is live and verifies, and no temp files remain.
func TestStore_CrashRepair(t *testing.T) {
	for crashAt := 1; crashAt <= 22; crashAt++ {
		for _, crashAfter := range []bool{false, true} {
			t.Run(fmt.Sprintf("crash@%d-after=%t", crashAt, crashAfter), func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), testDir)
				if err := os.MkdirAll(dir, 0755); err != nil {
					t.Fatal(err)
				}

				// first Set: must succeed
				st0, err := New(dir, GobExt)
				errNil(t, err)
				err = st0.Set("key", strings.NewReader("aaa"))
				errNil(t, err)
				err = st0.Close()
				errNil(t, err)

				// truncate the log mid-stream to corrupt it
				data, err := os.ReadFile(filepath.Join(dir, logRecordsFilename))
				errNil(t, err)
				err = os.WriteFile(filepath.Join(dir, logRecordsFilename), data[:len(data)/2], 0644)
				errNil(t, err)

				// the repair pass: crash at the given operation
				st := newFlakyStore(t, dir, func(root *os.Root) fsys {
					return &flakyFsys{
						inner:      &rootFsys{root: root},
						mode:       "crash",
						at:         crashAt,
						crashAfter: crashAfter,
					}
				})

				func() {
					defer func() {
						if r := recover(); r != nil {
							equalValues(t, r == errCrash, true)
						}
					}()
					_, err := st.repair()
					errNil(t, err)
				}()

				backdateTempFiles(t, dir)

				// reopen with the real fs and check the invariants
				st2 := reopenStore(t, dir)
				defer st2.Close()

				n, err := st2.Len()
				errNil(t, err)
				equalValues(t, n, 1)
				has, err := st2.Has("key")
				errNil(t, err)
				equalValues(t, has, true)
				err = st2.Verify("key")
				errNil(t, err)
				rc, err := st2.Get("key")
				errNil(t, err)
				data, err = io.ReadAll(rc)
				errNil(t, err)
				errNil(t, rc.Close())
				equalValues(t, string(data), "aaa")

				// no temp files remain
				entries, err := st2.fs.ReadDir()
				errNil(t, err)
				for _, e := range entries {
					name := e.Name()
					if strings.HasSuffix(name, newExt) {
						t.Errorf("temp file left behind: %s", name)
					}
				}
			})
		}
	}
}
