package kevlar

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const (
	testDir = "kevlar_test"
)

// mockKeyValues returns a keyValues with a preloaded in-memory log and no
// value files. The log contains:
// > create "1" @ts1, create "2" @ts2, update "2" @ts3, create "3" @ts4, cut "1" @ts5
// so the effective key set is {"2", "3"}. All Since/Len/FileModTime
// expectations are expressed against these records
func mockKeyValues(t *testing.T) *keyValues {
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
	return &keyValues{
		dir:      dir,
		ext:      GobExt,
		root:     root,
		lockFile: lockFile,
		log: []*logRecord{
			{
				Ts: 1,
				Mt: Create,
				Id: "1",
			},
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
		},
		mtx: new(sync.Mutex),
	}
}

// newKeyValues returns a New-produced KeyValues asserted to *keyValues for
// tests that need access to the internal log
func newKeyValues(t *testing.T, dir, ext string) *keyValues {
	ikv, err := New(dir, ext)
	errNil(t, err)
	kv, ok := ikv.(*keyValues)
	equalValues(t, ok, true)
	isNil(t, kv, false)
	return kv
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
	lkv, err := New(t.TempDir(), JsonExt)
	isNil(t, lkv, false)
	errNil(t, err)
}

func TestKeyValues_SetHasGetCut(t *testing.T) {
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
			kv, err := New(filepath.Join(t.TempDir(), testDir), GobExt)
			isNil(t, kv, false)
			errNil(t, err)

			// Set, Has
			for _, sk := range tt.set {
				err = kv.Set(sk, strings.NewReader(sk))
				errNil(t, err)
				equalValues(t, kv.Has(sk), true)
			}

			// Get: set keys are readable with their exact content,
			// missing keys fail
			for _, sk := range tt.set {
				rc, err := kv.Get(sk)
				errNil(t, err)
				isNil(t, rc, false)
				data, cerr := io.ReadAll(rc)
				errNil(t, cerr)
				equalValues(t, string(data), sk)
				errNil(t, rc.Close())
			}
			for mk := range tt.expMissing {
				rc, err := kv.Get(mk)
				errNonNil(t, err)
				isNil(t, rc, true)
			}

			// Cut removes keys: Has flips to false
			for _, ck := range tt.set {
				err = kv.Cut(ck)
				errNil(t, err)
				equalValues(t, kv.Has(ck), false)
			}
		})
	}
}

func TestKeyValues_Since(t *testing.T) {
	// expectations assume the mockKeyValues log:
	// create "1" @1, create "2" @2, update "2" @3, create "3" @4, cut "1" @5
	tests := []struct {
		since int64
		mts   []MutationType
		exp   map[string]MutationType
	}{
		{-1, []MutationType{}, map[string]MutationType{}},
		{-1, []MutationType{Create}, map[string]MutationType{"1": Create, "2": Create, "3": Create}},
		{-1, []MutationType{Create, Update}, map[string]MutationType{"1": Create, "2": Update, "3": Create}},
		{-1, []MutationType{Create, Update, Cut}, map[string]MutationType{"1": Cut, "2": Update, "3": Create}},

		{0, []MutationType{}, map[string]MutationType{}},
		{0, []MutationType{Create}, map[string]MutationType{"1": Create, "2": Create, "3": Create}},
		{0, []MutationType{Create, Update}, map[string]MutationType{"1": Create, "2": Update, "3": Create}},
		{0, []MutationType{Create, Update, Cut}, map[string]MutationType{"1": Cut, "2": Update, "3": Create}},

		{1, []MutationType{}, map[string]MutationType{}},
		{1, []MutationType{Create}, map[string]MutationType{"1": Create, "2": Create, "3": Create}},
		{1, []MutationType{Create, Update}, map[string]MutationType{"1": Create, "2": Update, "3": Create}},
		{1, []MutationType{Create, Update, Cut}, map[string]MutationType{"1": Cut, "2": Update, "3": Create}},

		{2, []MutationType{}, map[string]MutationType{}},
		{2, []MutationType{Create}, map[string]MutationType{"2": Create, "3": Create}},
		{2, []MutationType{Create, Update}, map[string]MutationType{"2": Update, "3": Create}},
		{2, []MutationType{Create, Update, Cut}, map[string]MutationType{"1": Cut, "2": Update, "3": Create}},

		{3, []MutationType{}, map[string]MutationType{}},
		{3, []MutationType{Create}, map[string]MutationType{"3": Create}},
		{3, []MutationType{Create, Update}, map[string]MutationType{"2": Update, "3": Create}},
		{3, []MutationType{Create, Update, Cut}, map[string]MutationType{"1": Cut, "2": Update, "3": Create}},

		// ts 4: key "1" only appears when its cut (@5) matches the filter
		{4, []MutationType{}, map[string]MutationType{}},
		{4, []MutationType{Create}, map[string]MutationType{"3": Create}},
		{4, []MutationType{Create, Update}, map[string]MutationType{"3": Create}},
		{4, []MutationType{Create, Update, Cut}, map[string]MutationType{"1": Cut, "3": Create}},

		// ts 5: only the cut of key "1" is in range
		{5, []MutationType{}, map[string]MutationType{}},
		{5, []MutationType{Create}, map[string]MutationType{}},
		{5, []MutationType{Create, Update}, map[string]MutationType{}},
		{5, []MutationType{Create, Update, Cut}, map[string]MutationType{"1": Cut}},

		{6, []MutationType{}, map[string]MutationType{}},
		{6, []MutationType{Create}, map[string]MutationType{}},
		{6, []MutationType{Create, Update}, map[string]MutationType{}},
		{6, []MutationType{Create, Update, Cut}, map[string]MutationType{}},
	}

	kv := mockKeyValues(t)

	for ii, tt := range tests {
		t.Run(strconv.Itoa(ii), func(t *testing.T) {

			res := kv.Since(tt.since, tt.mts...)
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

func TestKeyValues_LogModTime(t *testing.T) {
	start := timeNow()

	kv, err := New(filepath.Join(t.TempDir(), testDir), GobExt)
	isNil(t, kv, false)
	errNil(t, err)

	errNil(t, kv.Set("test", strings.NewReader("test")))

	// unknown keys report UnknownModTime
	cmt := kv.LogModTime("1")
	int64Equal(t, cmt, UnknownModTime)

	// known key reports a log timestamp not older than the Set above
	cmt = kv.LogModTime("test")
	int64GreaterOrEqual(t, cmt, start)
}

func TestKeyValues_Len(t *testing.T) {
	kv := mockKeyValues(t)
	isNil(t, kv, false)
	equalValues(t, kv.Len(), 2) // create 1; create 2; update 2; create 3; cut 1 = [2,3]
}

func TestKeyValues_FileModTime(t *testing.T) {
	start := timeNow()
	kv := mockKeyValues(t)
	// persist the mock log to disk without adding a record (also exercises
	// the writeLogRecord(nil) path); Set below then performs an Update for
	// the preloaded key "1"
	errNil(t, kv.writeLogRecord(nil))

	errNil(t, kv.Set("1", strings.NewReader("one")))

	mt, err := kv.FileModTime("1")
	errNil(t, err)
	int64GreaterOrEqual(t, mt, start)

	errNil(t, kv.Cut("1"))

	// cut keys have no value file: UnknownModTime
	mt, err = kv.FileModTime("1")
	errNil(t, err)
	int64Equal(t, mt, UnknownModTime)
}

func TestKeyValues_SetDedup(t *testing.T) {
	// setting the same content does not rewrite the value and does not
	// produce new log records
	kv := newKeyValues(t, filepath.Join(t.TempDir(), testDir), GobExt)

	errNil(t, kv.Set("1", strings.NewReader("1")))
	equalValues(t, len(kv.log), 1) // Create record

	errNil(t, kv.Set("1", strings.NewReader("1")))
	equalValues(t, len(kv.log), 1) // same content - no new records
}

func TestKeyValues_UpdateCompactsLog(t *testing.T) {
	// a changed-content Set appends an Update record that replaces the
	// previous Update record instead of growing the log
	kv := newKeyValues(t, filepath.Join(t.TempDir(), testDir), GobExt)

	errNil(t, kv.Set("1", strings.NewReader("1")))
	equalValues(t, len(kv.log), 1) // Create record

	errNil(t, kv.Set("1", strings.NewReader("2")))
	equalValues(t, len(kv.log), 2) // Update record

	errNil(t, kv.Set("1", strings.NewReader("3")))
	equalValues(t, len(kv.log), 2) // new Update replaces the old one
}

func TestKeyValues_CutCompactsLog(t *testing.T) {
	kv := newKeyValues(t, filepath.Join(t.TempDir(), testDir), GobExt)

	// build up: Create + Update for key "1"
	errNil(t, kv.Set("1", strings.NewReader("1")))
	errNil(t, kv.Set("1", strings.NewReader("2")))
	equalValues(t, len(kv.log), 2)

	// Cut removes all records for the key and leaves a single Cut record
	errNil(t, kv.Cut("1"))
	equalValues(t, len(kv.log), 1)
}

func TestKeyValues_GoroutineSafe(t *testing.T) {
	kv, err := New(filepath.Join(t.TempDir(), testDir), GobExt)

	isNil(t, kv, false)
	errNil(t, err)

	// each goroutine operates on a disjoint set of keys; concurrent
	// same-key operations are not exercised by this test
	pfxs := []string{"a", "b", "c", "d", "e"}
	vals := 10

	// first: concurrently set values in groups
	// in the end keyValues should contain all values

	var wg sync.WaitGroup
	for _, pfx := range pfxs {
		wg.Add(1)
		go func(kv KeyValues, p string) {
			defer wg.Done()
			for ii := 0; ii < vals; ii++ {
				aa := strconv.FormatInt(int64(ii), 10)
				err := kv.Set(p+aa, strings.NewReader(aa))
				errNil(t, err)
			}
		}(kv, pfx)
	}
	wg.Wait()

	equalValues(t, kv.Len(), len(pfxs)*vals)

	for _, pfx := range pfxs {
		wg.Add(1)
		go func(kv KeyValues, p string) {
			defer wg.Done()
			for ii := 0; ii < vals; ii++ {
				aa := strconv.FormatInt(int64(ii), 10)
				err := kv.Cut(p + aa)
				errNil(t, err)
			}
		}(kv, pfx)
	}
	wg.Wait()

	equalValues(t, kv.Len(), 0)
}

func TestKeyValues_SetEmptyValue(t *testing.T) {

	kv, err := New(filepath.Join(t.TempDir(), testDir), GobExt)

	isNil(t, kv, false)
	errNil(t, err)

	// an empty reader produces an empty value file; the key still exists
	err = kv.Set("1", new(bytes.Buffer))
	errNil(t, err)

	equalValues(t, kv.Len(), 1)

	rc, err := kv.Get("1")
	errNil(t, err)
	isNil(t, rc, false)
	data, err := io.ReadAll(rc)
	errNil(t, err)
	equalValues(t, len(data), 0)
	errNil(t, rc.Close())
}

func TestKeyValues_LargeValueRoundTrip(t *testing.T) {
	// A large binary payload round-trips through the atomic write, the hash
	// dedup and the read path. Note: Set buffers the whole payload in memory,
	// so this test stays in the tens-of-megabytes range.
	kv := newKeyValues(t, filepath.Join(t.TempDir(), testDir), GobExt)

	payload := make([]byte, 10<<20) // 10 MB
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}

	// Set, then dedup: the same content does not produce new log records
	errNil(t, kv.Set("big", bytes.NewReader(payload)))
	equalValues(t, len(kv.log), 1)
	errNil(t, kv.Set("big", bytes.NewReader(payload)))
	equalValues(t, len(kv.log), 1)

	// Get returns the exact bytes
	rc, err := kv.Get("big")
	errNil(t, err)
	data, err := io.ReadAll(rc)
	errNil(t, err)
	errNil(t, rc.Close())
	equalValues(t, string(data), string(payload))

	// Verify passes on the large payload
	errNil(t, kv.Verify("big"))

	// no temp files left behind
	entries, err := os.ReadDir(kv.dir)
	errNil(t, err)
	for _, e := range entries {
		equalValues(t, strings.HasSuffix(e.Name(), newExt), false)
	}
}

func TestKeyValues_UnsafeKey_LogIntact(t *testing.T) {

	dir := filepath.Join(t.TempDir(), testDir)
	kv, err := New(dir, GobExt)
	errNil(t, err)

	// "a b" is not a [A-Za-z0-9_-] key, so it is refused before any write.
	err = kv.Set("a b", strings.NewReader("reserved"))
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyUnsafe), true)

	equalValues(t, kv.Len(), 0)
	equalValues(t, kv.Has("a b"), false)

	err = kv.Set("regular", strings.NewReader("regular"))
	errNil(t, err)
	equalValues(t, kv.Len(), 1)

	// refused Set leaves the log intact: reopen and read back
	kv2, err := New(dir, GobExt)
	errNil(t, err)
	isNil(t, kv2, false)
	equalValues(t, kv2.Len(), 1)
	equalValues(t, kv2.Has("regular"), true)
	rc, err := kv2.Get("regular")
	errNil(t, err)
	isNil(t, rc, false)
	data, err := io.ReadAll(rc)
	errNil(t, err)
	equalValues(t, string(data), "regular")
	errNil(t, rc.Close())
}

func TestKeyValues_UnsafeKey_GetCut(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	kv, err := New(dir, GobExt)
	errNil(t, err)

	err = kv.Set("regular", strings.NewReader("regular"))
	errNil(t, err)

	// without the guard Get would hand out a value file named "a b.gob"
	rc, err := kv.Get("a b")
	errNonNil(t, err)
	isNil(t, rc, true)
	equalValues(t, errors.Is(err, ErrKeyUnsafe), true)

	// without the guard Cut would remove the value file named "a b.gob"
	err = kv.Cut("a b")
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyUnsafe), true)

	// log file was not touched: reopen and find the regular key
	kv2, err := New(dir, GobExt)
	errNil(t, err)
	isNil(t, kv2, false)
	equalValues(t, kv2.Len(), 1)
	equalValues(t, kv2.Has("regular"), true)
}

func TestKeyValues_EmptyKey(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	kv, err := New(dir, GobExt)
	errNil(t, err)

	// previously an empty key would produce a hidden value file named ".gob"
	err = kv.Set("", strings.NewReader("empty"))
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyEmpty), true)

	rc, err := kv.Get("")
	errNonNil(t, err)
	isNil(t, rc, true)
	equalValues(t, errors.Is(err, ErrKeyEmpty), true)

	err = kv.Cut("")
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyEmpty), true)

	equalValues(t, kv.Len(), 0)
	equalValues(t, kv.Has(""), false)

	// refused attempts leave the log untouched: regular keys still work
	err = kv.Set("regular", strings.NewReader("regular"))
	errNil(t, err)
	equalValues(t, kv.Len(), 1)

	kv2, err := New(dir, GobExt)
	errNil(t, err)
	isNil(t, kv2, false)
	equalValues(t, kv2.Len(), 1)
	equalValues(t, kv2.Has("regular"), true)
}

func TestKeyValues_UnsafeKey_Set(t *testing.T) {

	// keys must be [A-Za-z0-9_-]: anything else is refused before any write.
	// The strict check excludes the NTFS reserved names ($Mft etc.) by construction - they contain
	// "$", which is not allowed.
	unsafeKeys := []string{"a/b", "a\\b", "a:b", "a b", "a,b", "a.b", "$mft", "a@b", "a!b"}

	for _, key := range unsafeKeys {
		t.Run(key, func(t *testing.T) {
			kv, err := New(filepath.Join(t.TempDir(), testDir), GobExt)
			errNil(t, err)

			err = kv.Set(key, strings.NewReader("one"))
			errNonNil(t, err)
			equalValues(t, errors.Is(err, ErrKeyUnsafe), true)

			// refused Set leaves the log untouched
			equalValues(t, kv.Len(), 0)
			equalValues(t, kv.Has(key), false)
		})
	}
}

func TestKeyValues_ReservedKey(t *testing.T) {
	// "_log" is a valid key by construction, but its filename would collide
	// with the log, so it is refused with ErrKeyReserved
	dir := filepath.Join(t.TempDir(), testDir)
	kv, err := New(dir, GobExt)
	errNil(t, err)

	err = kv.Set("_log", strings.NewReader("sneaky"))
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyReserved), true)

	rc, err := kv.Get("_log")
	errNonNil(t, err)
	isNil(t, rc, true)
	equalValues(t, errors.Is(err, ErrKeyReserved), true)

	err = kv.Cut("_log")
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyReserved), true)

	equalValues(t, kv.Len(), 0)
	equalValues(t, kv.Has("_log"), false)

	// refused attempts leave the log intact: regular keys still work
	err = kv.Set("regular", strings.NewReader("regular"))
	errNil(t, err)
	equalValues(t, kv.Len(), 1)

	kv2, err := New(dir, GobExt)
	errNil(t, err)
	isNil(t, kv2, false)
	equalValues(t, kv2.Len(), 1)
	equalValues(t, kv2.Has("regular"), true)
}

func TestKeyValues_YouTubeKey(t *testing.T) {
	// hyphenated and YouTube-video-id-like keys round-trip: hyphens,
	// underscores and uppercase are all allowed
	dir := filepath.Join(t.TempDir(), testDir)
	kv, err := New(dir, GobExt)
	errNil(t, err)

	keys := []string{"video-title", "playlist-download-policy", "dQw4w9WgXcQ", "yt-dlp-latest-downloaded-version"}
	for _, key := range keys {
		err = kv.Set(key, strings.NewReader("content-"+key))
		errNil(t, err)
		equalValues(t, kv.Has(key), true)

		rc, err := kv.Get(key)
		errNil(t, err)
		data, err := io.ReadAll(rc)
		errNil(t, err)
		equalValues(t, string(data), "content-"+key)
		errNil(t, rc.Close())
	}

	// reopen and read back
	kv2, err := New(dir, GobExt)
	errNil(t, err)
	equalValues(t, kv2.Len(), len(keys))
	for _, key := range keys {
		equalValues(t, kv2.Has(key), true)
	}
}

func TestKeyValues_ConcurrentSameKey(t *testing.T) {
	kv, err := New(filepath.Join(t.TempDir(), testDir), GobExt)
	isNil(t, kv, false)
	errNil(t, err)
	ikv, ok := kv.(*keyValues)
	equalValues(t, ok, true)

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
				err := kv.Set("key", strings.NewReader(strconv.Itoa(i*iterations+j)))
				errNil(t, err)
			}
		}(i)
	}
	wg.Wait()

	equalValues(t, len(ikv.log), 2)

	// re-setting the content found on disk must be a no-op: the log hash
	// must match the file on disk, otherwise dedup would serve stale data
	rc, err := kv.Get("key")
	errNil(t, err)
	data, err := io.ReadAll(rc)
	errNil(t, err)
	errNil(t, rc.Close())

	n := len(ikv.log)
	err = kv.Set("key", strings.NewReader(string(data)))
	errNil(t, err)
	equalValues(t, len(ikv.log), n)
}

func TestKeyValues_TwoInstancesSameDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)

	// two instances on the same dir must serialize their mutations instead
	// of clobbering each other's in-memory logs
	kv1, err := New(dir, GobExt)
	isNil(t, kv1, false)
	errNil(t, err)
	kv2, err := New(dir, GobExt)
	isNil(t, kv2, false)
	errNil(t, err)

	err = kv1.Set("x", strings.NewReader("from kv1"))
	errNil(t, err)
	err = kv2.Set("y", strings.NewReader("from kv2"))
	errNil(t, err)

	// a fresh reader sees both keys
	kv3, err := New(dir, GobExt)
	isNil(t, kv3, false)
	errNil(t, err)
	equalValues(t, kv3.Len(), 2)
	equalValues(t, kv3.Has("x"), true)
	equalValues(t, kv3.Has("y"), true)

	// both instances can keep writing their own keys in any order
	err = kv1.Set("z", strings.NewReader("from kv1 again"))
	errNil(t, err)
	err = kv2.Set("w", strings.NewReader("from kv2 again"))
	errNil(t, err)

	kv4, err := New(dir, GobExt)
	isNil(t, kv4, false)
	errNil(t, err)
	equalValues(t, kv4.Len(), 4)
	equalValues(t, kv4.Has("x"), true)
	equalValues(t, kv4.Has("y"), true)
	equalValues(t, kv4.Has("z"), true)
	equalValues(t, kv4.Has("w"), true)
}

func TestKeyValues_StartupReconcile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)

	// a crashed Set leaves an orphan value file (no log record); a crashed
	// write leaves a ".new" temp file; the store owns the directory, so
	// ext-suffixed files with no alive record are deleted, while files that
	// don't look like store files are left alone
	kv, err := New(dir, GobExt)
	isNil(t, kv, false)
	errNil(t, err)

	err = kv.Set("regular", strings.NewReader("regular"))
	errNil(t, err)

	// simulate a crashed Set: value file with no log record
	err = os.WriteFile(filepath.Join(dir, "orphan.gob"), []byte("orphan"), 0644)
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

	kv2, err := New(dir, GobExt)
	isNil(t, kv2, false)
	errNil(t, err)

	// orphan and temp files are gone; the regular key and user data survive
	_, err = os.Stat(filepath.Join(dir, "orphan.gob"))
	errNonNil(t, err)
	_, err = os.Stat(filepath.Join(dir, "regular.gob.new"))
	errNonNil(t, err)
	_, err = os.Stat(filepath.Join(dir, "regular.gob"))
	errNil(t, err)
	_, err = os.Stat(filepath.Join(dir, "user.txt"))
	errNil(t, err)
	_, err = os.Stat(filepath.Join(dir, "user.new"))
	errNil(t, err)
	equalValues(t, kv2.Has("regular"), true)
}

func TestKeyValues_Verify(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	kv, err := New(dir, GobExt)
	isNil(t, kv, false)
	errNil(t, err)

	err = kv.Set("k", strings.NewReader("v"))
	errNil(t, err)

	// happy path: file hash matches the log record
	err = kv.Verify("k")
	errNil(t, err)

	// tamper with the file: hash no longer matches the log
	err = os.WriteFile(filepath.Join(dir, "k.gob"), []byte("tampered"), 0644)
	errNil(t, err)
	err = kv.Verify("k")
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrValueMismatch), true)

	// missing key
	err = kv.Verify("absent")
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyNotFound), true)

	// cut key
	err = kv.Cut("k")
	errNil(t, err)
	err = kv.Verify("k")
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyNotFound), true)
}

func TestKeyValues_NilReader(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	kv, err := New(dir, GobExt)
	isNil(t, kv, false)
	errNil(t, err)

	// a nil reader is a programmer error: return an error, not a panic
	err = kv.Set("k", nil)
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrNilReader), true)

	// refused attempts leave the log untouched: regular keys still work
	err = kv.Set("regular", strings.NewReader("regular"))
	errNil(t, err)
	equalValues(t, kv.Len(), 1)
}

func TestKeyValues_GetNotFound(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	kv, err := New(dir, GobExt)
	isNil(t, kv, false)
	errNil(t, err)

	// missing key: ErrKeyNotFound, not a raw os error
	rc, err := kv.Get("absent")
	isNil(t, rc, true)
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyNotFound), true)

	// missing after cut: same
	err = kv.Set("k", strings.NewReader("v"))
	errNil(t, err)
	err = kv.Cut("k")
	errNil(t, err)
	rc, err = kv.Get("k")
	isNil(t, rc, true)
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyNotFound), true)
}

func TestKeyValues_Close(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	kv, err := New(dir, GobExt)
	isNil(t, kv, false)
	errNil(t, err)

	err = kv.Set("k", strings.NewReader("v"))
	errNil(t, err)

	// Close releases the store's fds and is idempotent
	err = kv.Close()
	errNil(t, err)
	err = kv.Close()
	errNil(t, err)

	// file-backed operations after Close return ErrClosed
	rc, err := kv.Get("k")
	isNil(t, rc, true)
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrClosed), true)

	err = kv.Set("x", strings.NewReader("x"))
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrClosed), true)

	err = kv.Cut("k")
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrClosed), true)

	err = kv.Verify("k")
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrClosed), true)

	_, err = kv.FileModTime("k")
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrClosed), true)

	// in-memory reads still work
	equalValues(t, kv.Len(), 1)
	equalValues(t, kv.Has("k"), true)
}

func TestKeyValues_KeyTooLong(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	kv, err := New(dir, GobExt)
	errNil(t, err)

	// 128 chars is the limit: exactly 128 is accepted, 129 is refused
	longKey := strings.Repeat("a", 128)
	err = kv.Set(longKey, strings.NewReader("ok"))
	errNil(t, err)
	equalValues(t, kv.Len(), 1)

	tooLong := strings.Repeat("a", 129)
	err = kv.Set(tooLong, strings.NewReader("too long"))
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrKeyTooLong), true)
	equalValues(t, kv.Len(), 1)
}

func TestKeyValues_EmptyLogRepair(t *testing.T) {
	// a zero-length log is never a valid state (a successful write always
	// produces a non-empty stream) - it is treated as corrupt and rebuilt
	dir := filepath.Join(t.TempDir(), testDir)
	kv, err := New(dir, GobExt)
	errNil(t, err)

	err = kv.Set("a", strings.NewReader("aaa"))
	errNil(t, err)
	err = kv.Close()
	errNil(t, err)

	// wipe the log to zero bytes (torn write)
	err = os.WriteFile(filepath.Join(dir, logRecordsFilename), []byte{}, 0644)
	errNil(t, err)

	// New fails loudly with ErrLogCorrupt
	kv2, err := New(dir, GobExt)
	isNil(t, kv2, true)
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrLogCorrupt), true)

	// Repair rebuilds the log from the value files
	kv3, err := Repair(dir, GobExt)
	isNil(t, kv3, false)
	errNil(t, err)
	equalValues(t, kv3.Len(), 1)
	err = kv3.Verify("a")
	errNil(t, err)
	err = kv3.Close()
	errNil(t, err)
}

func TestKeyValues_Repair(t *testing.T) {
	// a corrupt log is detected as ErrLogCorrupt by New; Repair quarantines
	// it and rebuilds the log from the value files
	dir := filepath.Join(t.TempDir(), testDir)
	kv, err := New(dir, GobExt)
	errNil(t, err)

	err = kv.Set("a", strings.NewReader("aaa"))
	errNil(t, err)
	err = kv.Set("b", strings.NewReader("bbb"))
	errNil(t, err)
	err = kv.Close()
	errNil(t, err)

	// corrupt the log (torn write: truncated mid-stream)
	data, err := os.ReadFile(filepath.Join(dir, logRecordsFilename))
	errNil(t, err)
	err = os.WriteFile(filepath.Join(dir, logRecordsFilename), data[:len(data)/2], 0644)
	errNil(t, err)

	// New fails loudly with ErrLogCorrupt
	kv2, err := New(dir, GobExt)
	isNil(t, kv2, true)
	errNonNil(t, err)
	equalValues(t, errors.Is(err, ErrLogCorrupt), true)

	// Repair quarantines the corrupt log and rebuilds from the value files
	kv3, err := Repair(dir, GobExt)
	isNil(t, kv3, false)
	errNil(t, err)
	equalValues(t, kv3.Len(), 2)
	equalValues(t, kv3.Has("a"), true)
	equalValues(t, kv3.Has("b"), true)
	// hashes are rebuilt from content, so Verify passes
	err = kv3.Verify("a")
	errNil(t, err)
	err = kv3.Verify("b")
	errNil(t, err)
	// the corrupt log is quarantined, not silently destroyed
	_, err = os.Stat(filepath.Join(dir, corruptLogRecordsFilename))
	errNil(t, err)
	err = kv3.Close()
	errNil(t, err)

	// after repair the store reopens cleanly
	kv4, err := New(dir, GobExt)
	errNil(t, err)
	equalValues(t, kv4.Len(), 2)
	err = kv4.Close()
	errNil(t, err)
}

func TestKeyValues_KeyCaseSensitive(t *testing.T) {
	dir := filepath.Join(t.TempDir(), testDir)
	kv, err := New(dir, GobExt)
	errNil(t, err)

	// keys are case-sensitive (YouTube video IDs are case-sensitive):
	// "ABC" and "abc" are different keys
	err = kv.Set("ABC", strings.NewReader("one"))
	errNil(t, err)
	equalValues(t, kv.Len(), 1)
	equalValues(t, kv.Has("ABC"), true)
	equalValues(t, kv.Has("abc"), false)

	rc, err := kv.Get("ABC")
	errNil(t, err)
	data, err := io.ReadAll(rc)
	errNil(t, err)
	equalValues(t, string(data), "one")
	errNil(t, rc.Close())

	// the stored key is the exact form: reopen and read back
	kv2, err := New(dir, GobExt)
	errNil(t, err)
	equalValues(t, kv2.Has("ABC"), true)
	equalValues(t, kv2.Has("abc"), false)
}
