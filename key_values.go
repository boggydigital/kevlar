//go:build unix

// Package kevlar is a minimal filesystem-backed key-value store.
//
// The store owns the directory: at startup it removes temp files left behind by
// interrupted writes. If the directory state needs recovery — a corrupt log, a
// missing log with value files, stale records or orphans — New returns
// ErrRepairRequired and the store is not opened; Repair is the explicit recovery
// path. Backups and other data should live outside the store directory.
//
// Keys must be [A-Za-z0-9_-], case-sensitive, at most 128 chars — the store is
// designed for small keys (identities like int64 or UUID). Keys are mapped 1:1
// to value filenames (key + ext), so the filename is always the key.
// The extension must start with a dot, contain no path separators, and not be a
// name the store uses itself (.new, .lock, .corrupt).
//
// The store is designed for small stores: every mutation rewrites the log in
// full (O(n) read + write, n = total records), so very large logs are not
// supported. There are no transactions or buckets — per-key atomicity only.
//
// After Close, in-memory reads (Len, Keys, Has, Since, LogModTime) serve the last
// snapshot; file-backed operations (Get, Verify, FileModTime, Set and Cut)
// return ErrClosed.
//
// The store lock is non-blocking and fail-fast: if another instance holds the
// store, New, Set and Cut return ErrStoreLocked immediately. Retry with backoff
// or handle the error.
package kevlar

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"io"
	"iter"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const UnknownModTime = -1

var (
	ErrKeyReserved = errors.New("kevlar: reserved key")
	ErrKeyEmpty    = errors.New("kevlar: empty key")
	ErrKeyTooLong  = errors.New("kevlar: key too long")
	ErrKeyUnsafe   = errors.New("kevlar: unsafe key")
	// returned by New, Repair, Set and Cut when another instance holds the store lock;
	// the lock is non-blocking, so this is immediate rather than a wait
	ErrStoreLocked   = errors.New("kevlar: store locked by another instance")
	ErrKeyNotFound   = errors.New("kevlar: key not found")
	ErrValueMismatch = errors.New("kevlar: value hash does not match log")
	ErrNilReader     = errors.New("kevlar: nil reader")
	ErrClosed        = errors.New("kevlar: store is closed")
	ErrLogCorrupt    = errors.New("kevlar: corrupt log")
	ErrExtInvalid    = errors.New("kevlar: invalid extension")
	// returned by New when the directory state needs recovery: a corrupt log,
	// a missing log with value files, stale records or orphans. Repair is the
	// explicit recovery path.
	ErrRepairRequired = errors.New("kevlar: repair required")
)

// keyCharLimit bounds the key length.
// The store is designed for small keys (identities like int64 or UUID).
// A long key only wastes the O(n) log rewrite.
// 128 is generous for identities while staying well under the filesystem name limit (255 bytes).
const keyCharLimit = 128

// Store is a filesystem-backed key-value store. It is safe for concurrent use.
type Store struct {
	dir      string
	ext      string
	fs       fsys
	lockFile *os.File
	snap     atomic.Pointer[snapshot]
	mtx      sync.RWMutex
	closed   atomic.Bool
	// report is the recovery report from the startup repair pass; nil for a
	// store opened via New
	report *RecoveryReport
}

// validateExt rejects extensions that would break the store's filename mapping:
// empty, dotless, containing a path separator, or the names the store uses itself
// (.new temp files, .lock, .corrupt quarantine).
func validateExt(ext string) error {
	if ext == "" {
		return ErrExtInvalid
	}
	if !strings.HasPrefix(ext, ".") {
		return ErrExtInvalid
	}
	if strings.ContainsAny(ext, `/\`) {
		return ErrExtInvalid
	}
	switch ext {
	case ".new", ".lock", ".corrupt":
		return ErrExtInvalid
	}
	return nil
}

// open connects to the store at dir and returns a healthy instance. The store owns the
// directory: it removes temp files left behind by interrupted writes and repairs the log
// against the value files — a value file newer than the log is an interrupted Set and is
// adopted, an orphan older than the log is an interrupted Cut and is deleted, and a live
// record whose file is gone is dropped. Backups and other data should live outside the
// store directory.
//
// If repair is true and the log is corrupt, the corrupt log is quarantined and the log is
// rebuilt from the surviving value files before the instance is returned; a healthy log is a
// no-op. If another instance holds the store lock, open returns ErrStoreLocked immediately.
// On every error path the store lock is released and the files are closed.
// connect opens the directory and takes the store lock.
// The store holds everything needed for cleanup: the filesystem handle (which
// wraps the root) and the lock file.
func connect(dir, ext string) (*Store, error) {
	if err := validateExt(ext); err != nil {
		return nil, err
	}

	// make sure dir we're connecting to exists
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		if err = os.MkdirAll(dir, 0755); err != nil {
			return nil, err
		}
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}

	// the lock file is opened once and held for the instance's lifetime;
	// the flock is taken per mutation (see acquireStoreLock)
	lockFile, err := root.OpenFile(lockFilename, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		root.Close()
		return nil, err
	}

	st := &Store{
		dir:      dir,
		ext:      ext,
		fs:       &rootFsys{root: root},
		lockFile: lockFile,
	}

	// hold the store lock through the load and reconcile pass so no other
	// instance can be mid-mutation while we clean up
	if err = st.acquireStoreLock(); err != nil {
		lockFile.Close()
		root.Close()
		return nil, err
	}

	return st, nil
}

// cleanup releases the lock and closes the files.
func (st *Store) cleanup() {
	st.releaseStoreLock()
	st.lockFile.Close()
	st.fs.Close()
}

// New connects a new local key value storage at the specified directory and will use the
// specified extension for the value files.
// The store owns the directory: at startup it removes temp files left behind by interrupted
// writes. If the directory state needs recovery — a corrupt log, a missing log with value
// files, stale records or orphans — New returns ErrRepairRequired and the store is not
// opened; Repair is the explicit recovery path. Backups and other data should live outside
// the store directory.
//
// The extension must start with a dot, contain no path separators, and not be a name the
// store uses itself (.new, .lock, .corrupt).
//
// Keys must be [A-Za-z0-9_-], at most 128 chars - the store is designed for small keys
// (identities like int64 or UUID). Keys are case-sensitive.
// Keys are mapped 1:1 to value filenames (key + ext), so the filename is always the key.
//
// The store is designed for small stores: every mutation rewrites the log in full (O(n) read
// + write, n = total records), so very large logs are not supported.
//
// If another instance holds the store lock, New returns ErrStoreLocked immediately —
// the store is not opened. Retry with backoff or handle the error.
func New(dir, ext string) (*Store, error) {
	st, err := connect(dir, ext)
	if err != nil {
		return nil, err
	}

	// routine maintenance: remove temp files left behind by interrupted writes
	if err = st.removeTempFiles(); err != nil {
		st.cleanup()
		return nil, err
	}

	if err = st.confirmLogState(); err != nil {
		st.cleanup()
		return nil, err
	}

	if err = st.confirmCleanState(); err != nil {
		st.cleanup()
		return nil, err
	}

	st.releaseStoreLock()
	return st, nil
}

// Repair rebuilds the log from the value files when the log is corrupt.
// New fails with ErrRepairRequired in that case; Repair is the explicit recovery path.
// The corrupt log is copied to the quarantine filename for forensics (never silently destroyed),
// then the log is rebuilt from the surviving value files and rewritten atomically.
// Any ext-suffixed file in the directory is treated as a live value: key = filename sans
// extension, hash = computed from content, ts = file mtime (the original timestamps are
// unrecoverable).
// A file whose stem is not a valid key can never be a value file and is ignored.
// The store is reopened and returned healthy; a healthy log is a no-op.
// The recovery report is available via Store.Recovered: adopted keys, dropped keys
// and deleted orphans.
//
// If another instance holds the store lock, Repair returns ErrStoreLocked immediately —
// the store is not opened. Retry with backoff or handle the error.
func Repair(dir, ext string) (*Store, error) {
	st, err := connect(dir, ext)
	if err != nil {
		return nil, err
	}
	st, err = st.repair()
	if err != nil {
		return nil, err
	}
	st.releaseStoreLock()
	return st, nil
}

// repair rebuilds the log from the value files and reconciles the directory.
// The caller owns the store lock: every error path calls st.cleanup (which
// releases it), and the caller releases it on success.
func (st *Store) repair() (*Store, error) {
	report := &RecoveryReport{}

	// routine maintenance: remove temp files left behind by interrupted writes
	if err := st.removeTempFiles(); err != nil {
		st.cleanup()
		return nil, err
	}

	// load the log — a corrupt log is repaired; anything else is an error
	err := st.loadLogRecords()
	if err != nil && !errors.Is(err, ErrLogCorrupt) {
		st.cleanup()
		return nil, err
	}
	if err != nil {
		// quarantine the corrupt log for forensics before it is overwritten
		if err := st.quarantineLog(); err != nil {
			st.cleanup()
			return nil, err
		}
		records, err := st.rebuildLog(report)
		if err != nil {
			st.cleanup()
			return nil, err
		}
		if err := st.writeLogRecords(records); err != nil {
			st.cleanup()
			return nil, err
		}
		slog.Debug("kevlar: repair",
			"dir", st.dir,
			"quarantined", corruptLogRecordsFilename,
			"records", len(records),
		)
	}

	reconcileReport, err := st.reconcile()
	if err != nil {
		st.cleanup()
		return nil, err
	}
	report.Adopted = append(report.Adopted, reconcileReport.Adopted...)
	report.Dropped = append(report.Dropped, reconcileReport.Dropped...)
	report.Deleted = append(report.Deleted, reconcileReport.Deleted...)
	st.report = report
	return st, nil
}

// Recovered returns the recovery report from the startup repair pass —
// nil for a store opened via New
func (st *Store) Recovered() *RecoveryReport {
	return st.report
}

func timeNow() int64 {
	return time.Now().UTC().Unix()
}

// RecoveryReport describes what the startup recovery pass did.
type RecoveryReport struct {
	Adopted []string // keys whose files were adopted: interrupted Creates, or every file when the log is missing
	Dropped []string // keys whose records were dropped: live record whose file is gone
	Deleted []string // orphans deleted: interrupted Cuts
}

// snapshot is an immutable read-only view of the in-memory log. It is built
// once and published atomically; readers serve the published snapshot and never
// mutate it, so a concurrent mutation cannot race a reader.
type snapshot struct {
	log       logRecords
	index     map[string]*logRecord
	liveCount int
	// stat is the identity of the file the snapshot was built from: the read
	// path serves the snapshot only while the file is unchanged
	stat os.FileInfo
}

// buildSnapshot builds a snapshot from the given records.
func buildSnapshot(records logRecords, stat os.FileInfo) snapshot {
	index := make(map[string]*logRecord, len(records))
	for _, lr := range records {
		index[lr.Id] = lr
	}
	liveCount := 0
	for _, lr := range index {
		if lr.Mt != Cut {
			liveCount++
		}
	}
	return snapshot{records, index, liveCount, stat}
}

// identityMatches reports whether the snapshot's identity is the file's identity.
func identityMatches(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return false
	}
	if !os.SameFile(a, b) {
		return false
	}
	return a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// readSnapshotLocked returns the freshest view of the in-memory log. Caller must hold
// st.mtx.RLock. The guard is a stat: when the log is unchanged the published snapshot is
// served; when it changed, the records are decoded and published — the snapshot is
// immutable, so a concurrent mutation cannot race a reader.
// A missing log serves an empty snapshot; any other failure serves the published snapshot.
// A closed store serves the published snapshot without touching the disk.
func (st *Store) readSnapshotLocked() (snapshot, error) {
	if st.closed.Load() {
		return st.snapshot(), nil
	}
	stat, err := st.fs.Stat(logRecordsFilename)
	if os.IsNotExist(err) {
		return snapshot{}, nil
	}
	if err != nil {
		return st.snapshot(), err
	}
	if stat.Size() == 0 {
		return st.snapshot(), ErrLogCorrupt
	}
	snap := st.snapshot()
	if identityMatches(snap.stat, stat) {
		return snap, nil
	}
	logFile, err := st.fs.Open(logRecordsFilename)
	if err != nil {
		return st.snapshot(), err
	}
	defer logFile.Close()
	var records logRecords
	if err = gob.NewDecoder(logFile).Decode(&records); err != nil {
		return st.snapshot(), ErrLogCorrupt
	}
	decoded := buildSnapshot(records, stat)
	st.snap.Store(&decoded)
	return decoded, nil
}

// setLog replaces the in-memory log and rebuilds the index and live count from it.
func (st *Store) setLog(records logRecords, stat os.FileInfo) {
	snap := buildSnapshot(records, stat)
	st.snap.Store(&snap)
}

// records returns the current log records.
func (st *Store) records() logRecords {
	return st.snapshot().log
}

// snapshot returns the published snapshot, or an empty one when none was published.
func (st *Store) snapshot() snapshot {
	s := st.snap.Load()
	if s == nil {
		return snapshot{}
	}
	return *s
}

func (st *Store) createWriteOnlyFile(name string) (file, error) {
	// not using O_EXCL intentionally here (meaning new file will be created even if the old exists)
	// existing file presence would indicate an incomplete write (crash) during previous operation
	// which among other things would mean:
	// - existing log is in good condition and is only missing that last attempted operation
	// - it's unclear what state existing file is, so it's not worth trying to salvage it
	// - instead we're just ignoring it to avoid blocking (hopefully) good operations
	// O_TRUNC is required: a leftover file must not leave trailing bytes behind the new content
	return st.fs.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
}

func sha256Bytes(reader io.Reader) ([]byte, error) {
	h := sha256.New()
	_, err := io.Copy(h, reader)
	return h.Sum(nil), err
}

// loadLogRecords reads the log from disk.
// Caller must hold st.mtx. Mutations call it holding the store lock (see acquireStoreLock);
// reads call it without the lock, since the log is rewritten atomically and a read sees
// either the old or the new log. New calls it before the instance is shared, so no
// locking is needed there
//
// The read is skipped when the log is unchanged since the last load (size + mtime + inode):
// the published snapshot stays authoritative and the caller avoids a full read+decode
func (st *Store) loadLogRecords() error {

	stat, err := st.fs.Stat(logRecordsFilename)
	if os.IsNotExist(err) {
		st.setLog(nil, nil)
		return nil
	} else if err != nil {
		return err
	}

	snap := st.snapshot()
	if identityMatches(snap.stat, stat) {
		return nil
	}

	// a zero-length log is never a valid state (a successful write always
	// produces a non-empty stream), so it is treated as corrupt
	if stat.Size() == 0 {
		slog.Debug("kevlar: empty log file", "dir", st.dir)
		return ErrLogCorrupt
	}

	logFile, err := st.fs.Open(logRecordsFilename)
	if err != nil {
		return err
	}
	defer logFile.Close()

	// any decode error is corruption: a valid stream always carries type
	// definitions, so even an empty message (byteCount 0) is invalid
	var records logRecords
	if err = gob.NewDecoder(logFile).Decode(&records); err != nil {
		return ErrLogCorrupt
	}
	st.setLog(records, stat)

	slog.Debug("kevlar: log reload",
		"dir", st.dir,
		"records", len(records),
	)

	return nil
}

// acquireStoreLock takes the in-process mutex and the inter-instance flock
// for the store directory. The lock is held only for the commit, so two
// instances on the same dir cannot interleave commits and clobber each other's
// in-memory logs.
// Caller must not hold st.mtx before calling this
//
// The lock is taken non-blocking: if another instance holds the flock, this
// returns ErrStoreLocked immediately rather than waiting. The caller decides
// how to handle it (retry with backoff, drop, alert).
//
// Reads (Has, Get, Len, Keys, Since, LogModTime, FileModTime, Verify) do not take
// the lock: they reload the log from disk without it, so they are never blocked by a
// concurrent mutation.
func (st *Store) acquireStoreLock() error {
	st.mtx.Lock()
	if st.closed.Load() {
		st.mtx.Unlock()
		return ErrClosed
	}
	if err := syscall.Flock(int(st.lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		st.mtx.Unlock()
		return ErrStoreLocked
	}
	return nil
}

func (st *Store) releaseStoreLock() {
	syscall.Flock(int(st.lockFile.Fd()), syscall.LOCK_UN)
	st.mtx.Unlock()
}

// mtimeTolerance is the small window in which a value file's mtime is treated
// as doubtful: the clock may not move forward reliably, so a file whose mtime
// is not clearly older than the log is rehashed rather than trusted.
const mtimeTolerance = time.Millisecond

// tempFileMaxAge is the age after which a temp file is considered abandoned:
// a younger one may belong to an in-flight Set, whose phase 1 streams the
// payload to the temp file outside the store lock
const tempFileMaxAge = time.Hour

// hashFile returns the SHA-256 of the file's contents.
func (st *Store) hashFile(name string) ([]byte, error) {
	f, err := st.fs.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return nil, err
	}
	return hash.Sum(nil), nil
}

// removeTempFiles removes the temp files left behind by interrupted writes.
// Routine maintenance — no report, no error unless a file cannot be removed.
func (st *Store) removeTempFiles() error {
	entries, err := st.fs.ReadDir()
	if err != nil {
		return err
	}
	removed := 0
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, newExt) {
			continue
		}
		// only delete temp files this store creates: value temp files
		// (<value filename>.new) and the log temp file
		stem := strings.TrimSuffix(name, newExt)
		if name == logRecordsFilename+newExt ||
			(st.ext != "" && strings.HasSuffix(stem, st.ext)) {
			// a young temp file may belong to an in-flight Set: phase 1 streams
			// the payload to it outside the store lock, so deleting it would
			// fail that commit
			stat, err := st.fs.Stat(name)
			if err != nil {
				continue
			}
			if time.Since(stat.ModTime()) < tempFileMaxAge {
				continue
			}
			if err := st.fs.Remove(name); err != nil {
				return err
			}
			removed++
		}
	}
	if removed > 0 {
		slog.Debug("kevlar: temp cleanup", "dir", st.dir, "removed", removed)
	}
	return nil
}

// confirmLogState loads the log and returns ErrRepairRequired if the log is
// corrupt; a missing log is not an error
func (st *Store) confirmLogState() error {
	err := st.loadLogRecords()
	if err != nil && !os.IsNotExist(err) {
		if !errors.Is(err, ErrLogCorrupt) {
			return err
		}
		return ErrRepairRequired
	}
	return nil
}

// confirmCleanState returns ErrRepairRequired if the directory state needs
// recovery. The checks cover the data-relevant states that cannot be mitigated
// during connection: a live record whose file is gone, a value file with no
// live record (an interrupted create or cut, including every file when the log
// is missing), and a live record whose file is newer than the log with a
// different hash (an interrupted Set whose log write never happened).
// An older file with a wrong size or hash is damage, not an interrupted write —
// the record is kept and Verify reports the mismatch.
func (st *Store) confirmCleanState() error {
	entries, err := st.fs.ReadDir()
	if err != nil {
		return err
	}
	snap := st.snapshot()
	var logMtime time.Time
	if snap.stat != nil {
		logMtime = snap.stat.ModTime()
	}
	for _, e := range entries {
		name := e.Name()
		if name == lockFilename || name == logRecordsFilename {
			continue
		}
		if strings.HasSuffix(name, newExt) {
			continue
		}
		if st.ext == "" || !strings.HasSuffix(name, st.ext) {
			continue
		}
		key, err := st.validateKey(strings.TrimSuffix(name, st.ext))
		if err != nil {
			// not a file this store could have created: ignore it
			continue
		}
		stat, err := st.fs.Stat(name)
		if err != nil {
			continue
		}
		rec, ok := snap.index[key]
		if !ok || rec.Mt == Cut {
			// orphan: no live record — interrupted create or cut
			return ErrRepairRequired
		}
		// live record — suspect only if newer than the log
		suspect := !logMtime.IsZero() && !stat.ModTime().Before(logMtime.Add(-mtimeTolerance))
		if !suspect {
			continue
		}
		hash, err := st.hashFile(name)
		if err != nil {
			return err
		}
		if !slices.Equal(hash, rec.Hash) {
			return ErrRepairRequired
		}
	}
	// stale records: a live record whose file is gone
	for key, rec := range snap.index {
		if rec.Mt == Cut {
			continue
		}
		if _, err := st.fs.Stat(st.valueFilename(key)); err != nil {
			return ErrRepairRequired
		}
	}
	return nil
}

// reconcile repairs the store after an interrupted mutation.
// A value file must not be newer than the log: an interrupted Set renames the
// file before writing the log, so a file newer than the log is a renamed value
// whose log write never happened. Such files are rehashed and adopted.
// Orphans from an interrupted Cut are older than the log and are deleted.
// Stale records (a live record whose file is gone) are dropped. Files whose
// stem is not a valid key can never be value files and are ignored.
// Each adopted, dropped or deleted key is written with its own full log
// rewrite, so repairing a store with many orphans is O(n²) in log writes —
// acceptable for the small stores this package targets. The corrupt-log path
// batches instead: rebuildLog collects the records for a single write.
func (st *Store) reconcile() (*RecoveryReport, error) {
	report := &RecoveryReport{}
	entries, err := st.fs.ReadDir()
	if err != nil {
		return nil, err
	}

	logStat, err := st.fs.Stat(logRecordsFilename)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	var logMtime time.Time
	if err == nil {
		logMtime = logStat.ModTime()
	}

	// stale records: a live record whose file is gone claims a value that does
	// not exist — the record must go
	var stale []string
	for key, rec := range (st.snapshot()).index {
		if rec.Mt == Cut {
			continue
		}
		if _, err := st.fs.Stat(st.valueFilename(key)); err != nil {
			stale = append(stale, key)
		}
	}
	for _, key := range stale {
		if err := st.cutLogRecord(key); err != nil {
			return nil, err
		}
		report.Dropped = append(report.Dropped, key)
	}

	for _, e := range entries {
		name := e.Name()
		if name == lockFilename || name == logRecordsFilename {
			continue
		}
		if strings.HasSuffix(name, newExt) {
			continue
		}
		if st.ext == "" || !strings.HasSuffix(name, st.ext) {
			continue
		}
		key, err := st.validateKey(strings.TrimSuffix(name, st.ext))
		if err != nil {
			// not a file this store could have created: ignore it
			continue
		}
		stat, err := st.fs.Stat(name)
		if err != nil {
			continue
		}
		rec, ok := (st.snapshot()).index[key]
		if !ok || rec.Mt == Cut {
			// orphan: no live record — an interrupted create (newer than the log,
			// or the log missing) is adopted; an interrupted cut (older than a
			// present log) is deleted
			if logMtime.IsZero() || stat.ModTime().After(logMtime) {
				hash, err := st.hashFile(name)
				if err != nil {
					return nil, err
				}
				if err := st.createLogRecord(key, hash, stat.Size()); err != nil {
					return nil, err
				}
				report.Adopted = append(report.Adopted, key)
				continue
			}
			if err := st.fs.Remove(name); err != nil {
				return nil, err
			}
			report.Deleted = append(report.Deleted, key)
			continue
		}
		// live record — suspect only if newer than the log; an older file with a
		// wrong size or hash is damage, not an interrupted write — keep the record
		// and let Verify report the mismatch
		suspect := !logMtime.IsZero() && !stat.ModTime().Before(logMtime.Add(-mtimeTolerance))
		if !suspect {
			continue
		}
		hash, err := st.hashFile(name)
		if err != nil {
			return nil, err
		}
		if slices.Equal(hash, rec.Hash) {
			continue
		}
		// the log write never happened — adopt the file
		if err := st.updateLogRecord(key, hash, stat.Size()); err != nil {
			return nil, err
		}
		report.Adopted = append(report.Adopted, key)
	}
	if report.Adopted != nil || report.Dropped != nil || report.Deleted != nil {
		slog.Debug("kevlar: reconcile",
			"dir", st.dir,
			"adopted", report.Adopted,
			"dropped", report.Dropped,
			"deleted", report.Deleted,
		)
	}
	return report, nil
}

// quarantineLog copies the corrupt log to the quarantine filename for forensics.
// The copy is fatal: the corrupt log must not be silently destroyed, so a failed
// quarantine aborts the repair and leaves the corrupt log in place
func (st *Store) quarantineLog() error {
	src, err := st.fs.Open(logRecordsFilename)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := st.fs.OpenFile(corruptLogRecordsFilename, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	if _, err = io.Copy(dst, src); err != nil {
		dst.Close()
		return err
	}
	if err = dst.Sync(); err != nil {
		dst.Close()
		return err
	}
	return dst.Close()
}

// rebuildLog rebuilds the log from the value files. Any ext-suffixed file in the
// directory is treated as a live value: key = filename sans extension, hash =
// computed from content, ts = file mtime (the original timestamps are unrecoverable).
// This includes orphans: a crashed Set whose value was written but whose record
// never made it to the log.
// Resurrecting them is better than deleting them.
// A file whose stem is not a valid key can never be a value file and is ignored.
// Temp files and the quarantine file are skipped; temp files are removed at connection
func (st *Store) rebuildLog(report *RecoveryReport) (logRecords, error) {
	entries, err := st.fs.ReadDir()
	if err != nil {
		return nil, err
	}
	records := make(logRecords, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if name == lockFilename || name == logRecordsFilename || name == corruptLogRecordsFilename {
			continue
		}
		if strings.HasSuffix(name, newExt) {
			continue
		}
		if st.ext != "" && !strings.HasSuffix(name, st.ext) {
			continue
		}
		key, err := st.validateKey(strings.TrimSuffix(name, st.ext))
		if err != nil {
			// not a file this store could have created: ignore it
			continue
		}
		f, err := st.fs.Open(name)
		if err != nil {
			return nil, err
		}
		hash, err := sha256Bytes(f)
		f.Close()
		if err != nil {
			return nil, err
		}
		stat, err := st.fs.Stat(name)
		if err != nil {
			return nil, err
		}
		records = append(records, &logRecord{
			Id:   key,
			Ts:   stat.ModTime().UTC().Unix(),
			Mt:   Create,
			Hash: hash,
		})
		report.Adopted = append(report.Adopted, key)
	}
	slog.Debug("kevlar: rebuild",
		"dir", st.dir,
		"records", len(records),
	)
	return records, nil
}

func (st *Store) valueFilename(key string) string {
	return key + st.ext
}

// validateKey normalizes and validates a key.
// Keys must be [A-Za-z0-9_-], at most keyCharLimit chars - the store is designed for
// small keys (identities like int64 or UUID).
// Keys are case-sensitive (YouTube video IDs are case-sensitive); on case-insensitive
// filesystems, case-variant keys collide.
// The strict check excludes the NTFS reserved names ($Mft etc.) by construction - they
// contain "$", which is not allowed.
// The reserved-key guard refuses the log filename: "_log" is a valid key by construction,
// but its filename would collide with the log.
func (st *Store) validateKey(key string) (string, error) {
	if key == "" {
		return "", ErrKeyEmpty
	}
	if len(key) > keyCharLimit {
		return "", ErrKeyTooLong
	}
	for _, ch := range key {
		if !('0' <= ch && ch <= '9' || 'a' <= ch && ch <= 'z' || 'A' <= ch && ch <= 'Z' || ch == '-' || ch == '_') {
			return "", ErrKeyUnsafe
		}
	}
	if st.valueFilename(key) == logRecordsFilename {
		return "", ErrKeyReserved
	}
	return key, nil
}

func (st *Store) writeAtomically(name string, r io.Reader) error {

	newName := name + newExt

	newFile, err := st.createWriteOnlyFile(newName)
	if err != nil {
		return err
	}

	if _, err = io.Copy(newFile, r); err != nil {
		newFile.Close()
		return err
	}

	if err = newFile.Sync(); err != nil {
		newFile.Close()
		return err
	}

	if err = newFile.Close(); err != nil {
		return err
	}

	return st.moveIntoPlace(newName, name)
}

// moveIntoPlace moves the temp file into place and fsyncs the directory so the rename is durable
func (st *Store) moveIntoPlace(newName, name string) error {
	if _, err := st.fs.Stat(newName); err != nil {
		return err
	}
	if err := st.fs.Rename(newName, name); err != nil {
		return err
	}
	return st.syncDir()
}

// valueFileIntact reports whether the value file exists and its size matches
// the recorded size (the size of the last successful write), falling back to
// the payload size for records written before the size field existed.
// The log hash is the cheap dedup signal, but the file may be missing or altered behind the
// store's back; a missing file or a size mismatch means the payload must be rewritten.
// A same-size alteration is Verify's job, not dedup's cheap size check.
func (st *Store) valueFileIntact(key string, recordedSize, payloadSize int64) bool {
	stat, err := st.fs.Stat(st.valueFilename(key))
	if err != nil {
		return false
	}
	if recordedSize > 0 {
		return stat.Size() == recordedSize
	}
	return stat.Size() == payloadSize
}

func (st *Store) syncDir() error {
	return st.fs.SyncDir()
}

// createLogRecord appends a new Create log record
func (st *Store) createLogRecord(key string, hash []byte, size int64) error {
	rec := &logRecord{
		Id:   key,
		Ts:   timeNow(),
		Mt:   Create,
		Hash: hash,
		Size: size,
	}

	// build a new log rather than appending in place, so a failed write
	// leaves the published snapshot untouched (disk and memory stay consistent)
	snap := st.snapshot()
	newLog := make(logRecords, 0, len(snap.log)+1)
	newLog = append(newLog, snap.log...)
	newLog = append(newLog, rec)
	if err := st.writeLogRecords(newLog); err != nil {
		return err
	}
	return nil
}

// updateLogRecord removes all existing log records of type Update and
// appends a new Update log record
func (st *Store) updateLogRecord(key string, hash []byte, size int64) error {
	// build a new log rather than mutating the published snapshot in place, so a failed
	// write leaves the published snapshot untouched (disk and memory stay consistent)
	snap := st.snapshot()
	compactedLogRecords := make(logRecords, 0, len(snap.log))
	for _, lr := range snap.log {
		if lr.Id == key && lr.Mt == Update {
			continue
		}
		compactedLogRecords = append(compactedLogRecords, lr)
	}

	updLr := &logRecord{
		Id:   key,
		Ts:   timeNow(),
		Mt:   Update,
		Hash: hash,
		Size: size,
	}
	compactedLogRecords = append(compactedLogRecords, updLr)

	if err := st.writeLogRecords(compactedLogRecords); err != nil {
		return err
	}
	return nil
}

// cutLogRecord removes all existing log records (any type) for this key and
// appends a new Cut log record
func (st *Store) cutLogRecord(key string) error {
	// build a new log rather than mutating the published snapshot in place, so a failed
	// write leaves the published snapshot untouched (disk and memory stay consistent)
	snap := st.snapshot()
	compactedLogRecords := make(logRecords, 0, len(snap.log))
	for _, lr := range snap.log {
		if lr.Id == key {
			continue
		}
		compactedLogRecords = append(compactedLogRecords, lr)
	}

	rec := &logRecord{
		Id: key,
		Ts: timeNow(),
		Mt: Cut,
	}
	compactedLogRecords = append(compactedLogRecords, rec)

	if err := st.writeLogRecords(compactedLogRecords); err != nil {
		return err
	}
	return nil
}

// writeLogRecord appends a record to the log and writes it.
// Used by tests that need to force a log write without changing records; all other
// callers hold the mutex and use writeLogRecords
func (st *Store) writeLogRecord(rec *logRecord) error {
	st.mtx.Lock()
	defer st.mtx.Unlock()
	snap := st.snapshot()
	if rec == nil {
		return st.writeLogRecords(snap.log)
	}
	// build a new log rather than appending in place, so a failed write
	// leaves the published snapshot untouched (disk and memory stay consistent)
	newLog := make(logRecords, 0, len(snap.log)+1)
	newLog = append(newLog, snap.log...)
	newLog = append(newLog, rec)
	if err := st.writeLogRecords(newLog); err != nil {
		return err
	}
	return nil
}

// writeLogRecords writes the given records atomically and publishes the snapshot
// built from them. Caller must hold st.mtx
func (st *Store) writeLogRecords(records logRecords) error {
	buf := new(bytes.Buffer)
	if err := gob.NewEncoder(buf).Encode(records); err != nil {
		return err
	}
	if err := st.writeAtomically(logRecordsFilename, buf); err != nil {
		return err
	}
	// publish the snapshot built from the fresh file so the next read serves it
	stat, err := st.fs.Stat(logRecordsFilename)
	if err != nil {
		return err
	}
	st.setLog(records, stat)
	return nil
}

func (st *Store) currentHash(key string) []byte {
	if rec, ok := (st.snapshot()).index[key]; ok {
		// that should work even if the log record is Cut type
		return rec.Hash
	}
	return nil
}

// Len returns the number of live keys, or an error if the log cannot be read.
func (st *Store) Len() (int, error) {
	st.mtx.RLock()
	defer st.mtx.RUnlock()
	snap, err := st.readSnapshotLocked()
	if err != nil {
		return 0, err
	}
	return snap.liveCount, nil
}

// Keys returns an iterator over the stored keys in sorted order, or an error if the log
// cannot be read. The iterator is a snapshot taken under the mutex at call time, not a
// live view of the store.
func (st *Store) Keys() (iter.Seq[string], error) {
	st.mtx.RLock()
	defer st.mtx.RUnlock()
	snap, err := st.readSnapshotLocked()
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(snap.index))
	for key, rec := range snap.index {
		if rec.Mt != Cut {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return func(yield func(string) bool) {
		for _, key := range keys {
			if !yield(key) {
				return
			}
		}
	}, nil
}

func (st *Store) hasLocked(key string) bool {
	rec, ok := (st.snapshot()).index[key]
	return ok && rec.Mt != Cut
}

// Has reports whether the key is stored, or an error if the key is invalid or the log
// cannot be read.
func (st *Store) Has(key string) (bool, error) {
	st.mtx.RLock()
	defer st.mtx.RUnlock()
	key, err := st.validateKey(key)
	if err != nil {
		return false, err
	}
	snap, err := st.readSnapshotLocked()
	if err != nil {
		return false, err
	}
	rec, ok := snap.index[key]
	return ok && rec.Mt != Cut, nil
}

// Get opens the value file for the key and returns a ReadCloser for it. The
// caller holds a snapshot of the file at call time: a concurrent Set replaces
// the file, but this reader reads the old inode.
//
// The log is checked first: a key with no alive record — missing, or cut —
// is ErrKeyNotFound even if the file remains on disk (e.g. after a crash
// between the Cut steps). A file from a mid-flight Set is likewise not returned.
// An unreadable log is returned as an error.
func (st *Store) Get(key string) (io.ReadCloser, error) {
	key, err := st.validateKey(key)
	if err != nil {
		return nil, err
	}
	st.mtx.RLock()
	defer st.mtx.RUnlock()
	if st.closed.Load() {
		return nil, ErrClosed
	}
	snap, err := st.readSnapshotLocked()
	if err != nil {
		return nil, err
	}
	rec, ok := snap.index[key]
	if !ok || rec.Mt == Cut {
		return nil, ErrKeyNotFound
	}
	rc, err := st.fs.Open(st.valueFilename(key))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrKeyNotFound
		}
		return nil, err
	}
	slog.Debug("kevlar: get", "key", key)
	return rc, nil
}

// Verify compares the current value file hash with the hash recorded in the log for the key.
// The hash is computed outside the store lock, so concurrent reads are not blocked.
// It is not transactional: a concurrent Set on another instance may change the file mid-check.
// Returns nil if they match, ErrKeyNotFound if the key is not stored, and ErrValueMismatch if
// the file is missing or its hash differs. An unreadable log is returned as an error.
func (st *Store) Verify(key string) error {
	key, err := st.validateKey(key)
	if err != nil {
		return err
	}
	st.mtx.RLock()
	if st.closed.Load() {
		st.mtx.RUnlock()
		return ErrClosed
	}
	snap, err := st.readSnapshotLocked()
	if err != nil {
		st.mtx.RUnlock()
		return err
	}

	record := snap.index[key]
	if record == nil || record.Mt == Cut {
		st.mtx.RUnlock()
		return ErrKeyNotFound
	}
	// the hash is computed outside the lock, so concurrent reads are not blocked
	rc, err := st.fs.Open(st.valueFilename(key))
	st.mtx.RUnlock()
	if err != nil {
		return ErrValueMismatch
	}
	defer rc.Close()

	hash, err := sha256Bytes(rc)
	if err != nil {
		return err
	}
	if !slices.Equal(hash, record.Hash) {
		return ErrValueMismatch
	}
	slog.Debug("kevlar: verify ok", "key", key)
	return nil
}

// Set writes the value to storage if the value has changed since the last time it was written.
// This is validated with a SHA-256 hash that is stored in the log.
// The payload is streamed to a temp file while it is hashed, outside the store lock:
// a large payload does not block other instances. The temp file is moved into place only
// if the value actually changed, so large values are not buffered in memory.
//
// If the store is closed, Set returns ErrClosed before streaming. If another instance holds
// the store lock, Set returns ErrStoreLocked immediately — nothing is moved into place and no
// log record is written. The temp file is removed on every non-success return; a crash between
// the stream and the commit leaves it for the startup reconcile pass. Retry with backoff or
// handle the error.
func (st *Store) Set(key string, reader io.Reader) error {
	key, err := st.validateKey(key)
	if err != nil {
		return err
	}
	if reader == nil {
		return ErrNilReader
	}
	if st.closed.Load() {
		return ErrClosed
	}
	// phase 1: stream the payload to a unique temp file while hashing it, outside
	// the lock — the temp file is unique per in-flight write so concurrent Sets of
	// the same key do not race on it
	unique := make([]byte, 8)
	if _, err := rand.Read(unique); err != nil {
		return err
	}
	newName := key + "." + hex.EncodeToString(unique) + st.ext + newExt
	newFile, err := st.createWriteOnlyFile(newName)
	if err != nil {
		return err
	}
	// remove the temp file on every non-success return; a crash between the stream
	// and the commit leaves it for the startup reconcile pass
	moved := false
	conditionalRemove := func() {
		if !moved {
			if err := st.fs.Remove(newName); err != nil {
				slog.Debug("kevlar: set temp cleanup", "dir", st.dir, "err", err)
			}
		}
	}

	defer conditionalRemove()

	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(newFile, hash), reader)
	if err != nil {
		newFile.Close()
		return err
	}
	if err = newFile.Sync(); err != nil {
		newFile.Close()
		return err
	}
	if err = newFile.Close(); err != nil {
		return err
	}
	hashBytes := hash.Sum(nil)

	// phase 2: commit under the lock — reload the log so concurrent instances on the
	// same dir don't clobber each other's records
	if err := st.acquireStoreLock(); err != nil {
		return err
	}
	defer st.releaseStoreLock()
	if err := st.loadLogRecords(); err != nil {
		return err
	}

	currentHash := st.currentHash(key)
	var recordedSize int64
	if rec, ok := (st.snapshot()).index[key]; ok {
		recordedSize = rec.Size
	}

	if slices.Equal(hashBytes, currentHash) && st.valueFileIntact(key, recordedSize, size) {
		// the payload matches the log hash and the value file is intact:
		// discard the temp file and skip the write
		slog.Debug("kevlar: set skipped", "key", key, "deduped", true)
		return nil
	}

	if err = st.moveIntoPlace(newName, st.valueFilename(key)); err != nil {
		return err
	}
	moved = true

	switch st.hasLocked(key) {
	case true:
		err = st.updateLogRecord(key, hashBytes, size)
	default:
		err = st.createLogRecord(key, hashBytes, size)
	}
	if err != nil {
		return err
	}

	slog.Debug("kevlar: set", "key", key, "bytes", size, "deduped", false)
	return nil
}

// Cut removes the value from storage in the following sequence of events:
// - Cut operation log value is added
// - stored value is removed
//
// If another instance holds the store lock, Cut returns ErrStoreLocked immediately —
// nothing is removed and no log record is written. Retry with backoff or handle the error.
func (st *Store) Cut(key string) error {
	key, err := st.validateKey(key)
	if err != nil {
		return err
	}
	if err := st.acquireStoreLock(); err != nil {
		return err
	}
	defer st.releaseStoreLock()
	// reload the log so concurrent instances on the same dir don't clobber each other's records
	if err := st.loadLogRecords(); err != nil {
		return err
	}
	if !st.hasLocked(key) {
		return nil
	}

	// write the Cut record first, then remove the value file: a crash
	// between the two leaves an orphan value file, which the startup
	// reconcile pass removes.
	// The old order left a live record with a missing file, which nothing could recover
	if err := st.cutLogRecord(key); err != nil {
		return err
	}

	absValueFilename := st.valueFilename(key)
	if _, err := st.fs.Stat(absValueFilename); err == nil {
		if err = st.fs.Remove(absValueFilename); err != nil {
			return err
		}
	}

	slog.Debug("kevlar: cut", "key", key)
	return nil
}

// Since returns the effective mutation type per key for records at or after ts, filtered by
// the given mutation types, or an error if the log cannot be read. With no mutation types,
// all records are returned. The last matching record wins, so the returned set is a snapshot
// of the effective state. When filtered, a key whose last record is a Cut is only reported
// when Cut is requested — a change-feed consumer must not be pointed at a dead key.
func (st *Store) Since(ts int64, mts ...MutationType) (iter.Seq2[string, MutationType], error) {
	st.mtx.RLock()
	defer st.mtx.RUnlock()
	snap, err := st.readSnapshotLocked()
	if err != nil {
		return nil, err
	}
	// the last record per key is the effective state: a cut key is only reported
	// when Cut is requested, so a change-feed consumer is never pointed at a key
	// that no longer exists
	last := make(map[string]*logRecord)
	for _, lr := range snap.log {
		last[lr.Id] = lr
	}
	results := make(map[string]MutationType)
	for _, lr := range snap.log {
		if lr.Ts >= ts && (len(mts) == 0 || slices.Contains(mts, lr.Mt)) {
			results[lr.Id] = lr.Mt
		}
	}
	if len(mts) > 0 && !slices.Contains(mts, Cut) {
		for key, lr := range last {
			if lr.Mt == Cut {
				delete(results, key)
			}
		}
	}
	return maps.All(results), nil
}

// LogModTime returns the log timestamp of the last record for the key, or UnknownModTime
// if the key has no records, or an error if the key is invalid or the log cannot be read.
func (st *Store) LogModTime(key string) (int64, error) {
	st.mtx.RLock()
	defer st.mtx.RUnlock()
	key, err := st.validateKey(key)
	if err != nil {
		return UnknownModTime, err
	}
	snap, err := st.readSnapshotLocked()
	if err != nil {
		return UnknownModTime, err
	}
	if rec, ok := snap.index[key]; ok {
		return rec.Ts, nil
	}
	return UnknownModTime, nil
}

// FileModTime returns the value file's mtime in seconds, or UnknownModTime
// (without an error) if the key has no value file.
func (st *Store) FileModTime(key string) (int64, error) {
	st.mtx.RLock()
	defer st.mtx.RUnlock()
	if st.closed.Load() {
		return UnknownModTime, ErrClosed
	}
	key, err := st.validateKey(key)
	if err != nil {
		return UnknownModTime, err
	}
	if stat, err := st.fs.Stat(st.valueFilename(key)); err == nil {
		return stat.ModTime().UTC().Unix(), nil
	} else if os.IsNotExist(err) {
		return UnknownModTime, nil
	} else {
		return UnknownModTime, err
	}
}

// Close releases the store's resources (the lock file and the root).
// It is idempotent. File-backed operations after Close return ErrClosed; in-memory
// reads (Len, Keys, Has, Since, LogModTime) still work
func (st *Store) Close() error {
	st.mtx.Lock()
	defer st.mtx.Unlock()
	if st.closed.Load() {
		return nil
	}
	st.closed.Store(true)
	// best-effort: close both even on error
	err := st.lockFile.Close()
	if rerr := st.fs.Close(); err == nil {
		err = errors.Join(rerr, err)
	}
	return err
}
