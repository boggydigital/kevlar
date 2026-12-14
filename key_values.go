package kevlar

import (
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"errors"
	"io"
	"iter"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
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
)

// keyCharLimit bounds the key length.
// The store is designed for small keys (identities like int64 or UUID).
// A long key only wastes the O(n) log rewrite.
// 128 is generous for identities while staying well under the filesystem name limit (255 bytes).
const keyCharLimit = 128

type keyValues struct {
	dir      string
	ext      string
	root     *os.Root
	lockFile *os.File
	log      logRecords
	mtx      *sync.Mutex
	closed   bool
	logSize  int64
	logMtime time.Time
	logStat  os.FileInfo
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

// New connects a new local key value storage at the specified directory and will use the
// specified extension for the value files.
// The store owns the directory: at startup it removes files with no alive log record (orphan
// value files from a crashed Set) and temp files left behind by interrupted writes, so
// backups and other data should live outside the store directory.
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
func New(dir, ext string) (KeyValues, error) {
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

	kv := &keyValues{
		dir:      dir,
		ext:      ext,
		root:     root,
		lockFile: lockFile,
		mtx:      new(sync.Mutex),
	}

	// hold the store lock through the load and reconcile pass so no other
	// instance can be mid-mutation while we clean up
	if err = kv.acquireStoreLock(); err != nil {
		lockFile.Close()
		root.Close()
		return nil, err
	}

	if err = kv.loadLogRecords(); err != nil && !os.IsNotExist(err) {
		slog.Error("kevlar: log load failed", "dir", dir, "err", err)
		kv.releaseStoreLock()
		lockFile.Close()
		root.Close()
		return nil, err
	}

	if err = kv.reconcile(); err != nil {
		slog.Error("kevlar: reconcile failed", "dir", dir, "err", err)
		kv.releaseStoreLock()
		lockFile.Close()
		root.Close()
		return nil, err
	}

	kv.releaseStoreLock()
	slog.Info("kevlar: opened",
		"dir", dir,
		"ext", ext,
		"records", len(kv.log),
	)
	return kv, nil
}

// Repair rebuilds the log from the value files when the log is corrupt.
// New fails with ErrLogCorrupt in that case; Repair is the explicit recovery path.
// The corrupt log is copied to the quarantine filename for forensics (never silently destroyed),
// then the log is rebuilt from the surviving value files and rewritten atomically.
// Any ext-suffixed file in the directory is treated as a live value: key = filename sans
// extension, hash = computed from content, ts = file mtime (the original timestamps are
// unrecoverable).
// A file whose stem is not a valid key aborts the repair.
// The store is reopened and returned healthy; a healthy log is a no-op.
//
// If another instance holds the store lock, Repair returns ErrStoreLocked immediately —
// the store is not opened. Retry with backoff or handle the error.
func Repair(dir, ext string) (KeyValues, error) {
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

	kv := &keyValues{
		dir:      dir,
		ext:      ext,
		root:     root,
		lockFile: lockFile,
		mtx:      new(sync.Mutex),
	}

	// hold the store lock through the load and reconcile pass so no other
	// instance can be mid-mutation while we clean up
	if err = kv.acquireStoreLock(); err != nil {
		lockFile.Close()
		root.Close()
		return nil, err
	}

	repaired := false
	if err = kv.loadLogRecords(); err != nil && !os.IsNotExist(err) {
		if !errors.Is(err, ErrLogCorrupt) {
			slog.Error("kevlar: log load failed", "dir", dir, "err", err)
			kv.releaseStoreLock()
			lockFile.Close()
			root.Close()
			return nil, err
		}
		// quarantine the corrupt log for forensics before it is overwritten
		if err = kv.quarantineLog(); err != nil {
			slog.Error("kevlar: quarantine failed", "dir", dir, "err", err)
			kv.releaseStoreLock()
			lockFile.Close()
			root.Close()
			return nil, err
		}
		records, err := kv.rebuildLog()
		if err != nil {
			slog.Error("kevlar: rebuild failed", "dir", dir, "err", err)
			kv.releaseStoreLock()
			lockFile.Close()
			root.Close()
			return nil, err
		}
		if err = kv.writeLogRecords(records); err != nil {
			slog.Error("kevlar: repair write failed", "dir", dir, "err", err)
			kv.releaseStoreLock()
			lockFile.Close()
			root.Close()
			return nil, err
		}
		kv.log = records
		repaired = true
		slog.Info("kevlar: repair",
			"dir", dir,
			"quarantined", corruptLogRecordsFilename,
			"records", len(records),
		)
	} else if err == nil {
		slog.Debug("kevlar: repair skipped", "dir", dir)
	}

	if err = kv.reconcile(); err != nil {
		slog.Error("kevlar: reconcile failed", "dir", dir, "err", err)
		kv.releaseStoreLock()
		lockFile.Close()
		root.Close()
		return nil, err
	}

	kv.releaseStoreLock()
	if !repaired {
		slog.Info("kevlar: opened",
			"dir", dir,
			"ext", ext,
			"records", len(kv.log),
		)
	}
	return kv, nil
}

func timeNow() int64 {
	return time.Now().UTC().Unix()
}

func (kv *keyValues) createWriteOnlyFile(name string) (*os.File, error) {
	// not using O_EXCL intentionally here (meaning new file will be created even if the old exists)
	// existing file presence would indicate an incomplete write (crash) during previous operation
	// which among other things would mean:
	// - existing log is in good condition and is only missing that last attempted operation
	// - it's unclear what state existing file is, so it's not worth trying to salvage it
	// - instead we're just ignoring it to avoid blocking (hopefully) good operations
	// O_TRUNC is required: a leftover file must not leave trailing bytes behind the new content
	return kv.root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
}

func sha256Bytes(reader io.Reader) ([]byte, error) {
	h := sha256.New()
	_, err := io.Copy(h, reader)
	return h.Sum(nil), err
}

// loadLogRecords reads the log from disk.
// Caller must hold kv.mtx. Mutations call it holding the store lock (see acquireStoreLock);
// reads call it without the lock, since the log is rewritten atomically and a read sees
// either the old or the new log. New calls it before the instance is shared, so no
// locking is needed there
//
// The read is skipped when the log is unchanged since the last load (size + mtime + inode):
// kv.log stays authoritative and the caller avoids a full read+decode
func (kv *keyValues) loadLogRecords() error {

	stat, err := kv.root.Stat(logRecordsFilename)
	if os.IsNotExist(err) {
		kv.log = nil
		kv.logSize, kv.logMtime = 0, time.Time{}
		kv.logStat = nil
		return nil
	} else if err != nil {
		return err
	}

	if kv.logSize == stat.Size() && kv.logMtime.Equal(stat.ModTime()) &&
		kv.logStat != nil && os.SameFile(kv.logStat, stat) {
		return nil
	}

	// a zero-length log is never a valid state (a successful write always
	// produces a non-empty stream), so it is treated as corrupt
	if stat.Size() == 0 {
		slog.Debug("kevlar: empty log file", "dir", kv.dir)
		return ErrLogCorrupt
	}

	logFile, err := kv.root.Open(logRecordsFilename)
	if err != nil {
		return err
	}
	defer logFile.Close()

	// any decode error is corruption: a valid stream always carries type
	// definitions, so even an empty message (byteCount 0) is invalid
	if err = gob.NewDecoder(logFile).Decode(&kv.log); err != nil {
		return ErrLogCorrupt
	}

	kv.logSize = stat.Size()
	kv.logMtime = stat.ModTime()
	kv.logStat = stat

	slog.Debug("kevlar: log reload",
		"dir", kv.dir,
		"records", len(kv.log),
	)

	return nil
}

// reloadForRead refreshes the in-memory log for the read path. The store lock is not taken:
// mutations rewrite the log atomically, so a read sees either the old or the new log.
// A failed reload is not reported: the snapshot is served instead.
func (kv *keyValues) reloadForRead() {
	if err := kv.loadLogRecords(); err != nil {
		slog.Debug("kevlar: log reload failed, serving snapshot", "dir", kv.dir, "err", err)
	}
}

// acquireStoreLock takes the in-process mutex and the inter-instance flock
// for the store directory. The lock is held only for the duration of a
// mutation, so two instances on the same dir serialize their mutations
// instead of clobbering each other's in-memory logs.
// Caller must not hold kv.mtx before calling this
//
// The lock is taken non-blocking: if another instance holds the flock, this
// returns ErrStoreLocked immediately rather than waiting. The caller decides
// how to handle it (retry with backoff, drop, alert).
//
// Reads (Has, Get, Len, Keys, Since, LogModTime, FileModTime, Verify) do not take
// the lock: they reload the log from disk without it, so they are never blocked by a
// concurrent mutation.
func (kv *keyValues) acquireStoreLock() error {
	kv.mtx.Lock()
	if kv.closed {
		kv.mtx.Unlock()
		return ErrClosed
	}
	if err := syscall.Flock(int(kv.lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		kv.mtx.Unlock()
		return ErrStoreLocked
	}
	return nil
}

func (kv *keyValues) releaseStoreLock() {
	syscall.Flock(int(kv.lockFile.Fd()), syscall.LOCK_UN)
	kv.mtx.Unlock()
}

// reconcile cleans up files left behind by interrupted operations:
// - ".new" temp files this store creates (value temp files and the log temp file) from a crashed write
// - value files with no alive log record (a crashed Set wrote the value, but never wrote the log record)
// The store owns the directory: files with no alive record are deleted here.
// Backups and other data should live outside the store directory
func (kv *keyValues) reconcile() error {
	dirFile, err := kv.root.Open(".")
	if err != nil {
		return err
	}
	defer dirFile.Close()
	entries, err := dirFile.ReadDir(-1)
	if err != nil {
		return err
	}

	owned := make(map[string]bool)
	for key := range kv.keysLocked() {
		owned[kv.valueFilename(key)] = true
	}

	var deleted []string
	for _, e := range entries {
		name := e.Name()
		if name == lockFilename || name == logRecordsFilename {
			continue
		}
		if strings.HasSuffix(name, newExt) {
			// only delete temp files this store creates: value temp files
			// (<value filename>.new) and the log temp file
			stem := strings.TrimSuffix(name, newExt)
			if name == logRecordsFilename+newExt ||
				(kv.ext != "" && strings.HasSuffix(stem, kv.ext)) {
				if err := kv.root.Remove(name); err != nil {
					return err
				}
				deleted = append(deleted, name)
			}
			continue
		}
		if kv.ext != "" && strings.HasSuffix(name, kv.ext) && !owned[name] {
			if err := kv.root.Remove(name); err != nil {
				return err
			}
			deleted = append(deleted, name)
		}
	}
	if len(deleted) > 0 {
		slog.Info("kevlar: reconcile",
			"dir", kv.dir,
			"deleted", deleted,
		)
	}
	return nil
}

// quarantineLog copies the corrupt log to the quarantine filename for forensics.
// The copy is fatal: the corrupt log must not be silently destroyed, so a failed
// quarantine aborts the repair and leaves the corrupt log in place
func (kv *keyValues) quarantineLog() error {
	src, err := kv.root.Open(logRecordsFilename)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := kv.root.OpenFile(corruptLogRecordsFilename, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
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
// A file whose stem is not a valid key aborts the repair.
// Temp files and the quarantine file are skipped; the reconcile pass cleans up temp files
// afterwards
func (kv *keyValues) rebuildLog() (logRecords, error) {
	entries, err := os.ReadDir(kv.dir)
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
		if kv.ext != "" && !strings.HasSuffix(name, kv.ext) {
			continue
		}
		key, err := kv.validateKey(strings.TrimSuffix(name, kv.ext))
		if err != nil {
			return nil, err
		}
		f, err := kv.root.Open(name)
		if err != nil {
			return nil, err
		}
		hash, err := sha256Bytes(f)
		f.Close()
		if err != nil {
			return nil, err
		}
		stat, err := kv.root.Stat(name)
		if err != nil {
			return nil, err
		}
		records = append(records, &logRecord{
			Id:   key,
			Ts:   stat.ModTime().UTC().Unix(),
			Mt:   Create,
			Hash: hash,
		})
	}
	slog.Debug("kevlar: rebuild",
		"dir", kv.dir,
		"records", len(records),
	)
	return records, nil
}

func (kv *keyValues) valueFilename(key string) string {
	return key + kv.ext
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
func (kv *keyValues) validateKey(key string) (string, error) {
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
	if kv.valueFilename(key) == logRecordsFilename {
		return "", ErrKeyReserved
	}
	return key, nil
}

func (kv *keyValues) writeAtomically(name string, r io.Reader) error {

	newName := name + newExt

	newFile, err := kv.createWriteOnlyFile(newName)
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

	return kv.moveIntoPlace(newName, name)
}

// moveIntoPlace moves the temp file into place and fsyncs the directory so the rename is durable
func (kv *keyValues) moveIntoPlace(newName, name string) error {
	if _, err := kv.root.Stat(newName); err != nil {
		return err
	}
	if err := kv.root.Rename(newName, name); err != nil {
		return err
	}
	return kv.syncDir()
}

// valueFileIntact reports whether the value file exists and holds exactly the payload size.
// The log hash is the cheap dedup signal, but the file may be missing or altered behind the
// store's back; a missing file or a size mismatch means the payload must be rewritten.
// A same-size alteration is Verify's job, not dedup's cheap size check.
func (kv *keyValues) valueFileIntact(key string, size int64) bool {
	stat, err := kv.root.Stat(kv.valueFilename(key))
	if err != nil {
		return false
	}
	return stat.Size() == size
}

func (kv *keyValues) syncDir() error {
	dirFile, err := kv.root.Open(".")
	if err != nil {
		return err
	}
	defer dirFile.Close()
	return dirFile.Sync()
}

// createLogRecord appends a new Create log record
func (kv *keyValues) createLogRecord(key string, hash []byte) error {
	rec := &logRecord{
		Id:   key,
		Ts:   timeNow(),
		Mt:   Create,
		Hash: hash,
	}

	// build a new log rather than appending in place, so a failed write
	// leaves kv.log untouched (disk and memory stay consistent)
	newLog := make(logRecords, 0, len(kv.log)+1)
	newLog = append(newLog, kv.log...)
	newLog = append(newLog, rec)
	if err := kv.writeLogRecords(newLog); err != nil {
		return err
	}
	kv.log = newLog
	return nil
}

// updateLogRecord removes all existing log records of type Update and
// appends a new Update log record
func (kv *keyValues) updateLogRecord(key string, hash []byte) error {
	// build a new log rather than mutating kv.log in place, so a failed
	// write leaves kv.log untouched (disk and memory stay consistent)
	compactedLogRecords := make(logRecords, 0, len(kv.log))
	for _, lr := range kv.log {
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
	}
	compactedLogRecords = append(compactedLogRecords, updLr)

	if err := kv.writeLogRecords(compactedLogRecords); err != nil {
		return err
	}
	kv.log = compactedLogRecords
	return nil
}

// cutLogRecord removes all existing log records (any type) for this key and
// appends a new Cut log record
func (kv *keyValues) cutLogRecord(key string) error {
	// build a new log rather than mutating kv.log in place, so a failed
	// write leaves kv.log untouched (disk and memory stay consistent)
	compactedLogRecords := make(logRecords, 0, len(kv.log))
	for _, lr := range kv.log {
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

	if err := kv.writeLogRecords(compactedLogRecords); err != nil {
		return err
	}
	kv.log = compactedLogRecords
	return nil
}

// writeLogRecord appends a record to the log and writes it.
// Used by tests that need to force a log write without changing records; all other
// callers hold the mutex and use writeLogRecords
func (kv *keyValues) writeLogRecord(rec *logRecord) error {
	kv.mtx.Lock()
	defer kv.mtx.Unlock()
	if rec == nil {
		return kv.writeLogRecords(kv.log)
	}
	// build a new log rather than appending in place, so a failed write
	// leaves kv.log untouched (disk and memory stay consistent)
	newLog := make(logRecords, 0, len(kv.log)+1)
	newLog = append(newLog, kv.log...)
	newLog = append(newLog, rec)
	if err := kv.writeLogRecords(newLog); err != nil {
		return err
	}
	kv.log = newLog
	return nil
}

// writeLogRecords writes the given records atomically. Caller must hold kv.mtx
func (kv *keyValues) writeLogRecords(records logRecords) error {
	buf := new(bytes.Buffer)
	if err := gob.NewEncoder(buf).Encode(records); err != nil {
		return err
	}
	if err := kv.writeAtomically(logRecordsFilename, buf); err != nil {
		return err
	}
	// refresh the identity so the next loadLogRecords skips the read
	if stat, err := kv.root.Stat(logRecordsFilename); err == nil {
		kv.logSize = stat.Size()
		kv.logMtime = stat.ModTime()
	}
	return nil
}

func (kv *keyValues) currentHash(key string) []byte {
	for _, lr := range slices.Backward(kv.log) {
		if lr.Id == key {
			// that should work even if the log record is Cut type
			return lr.Hash
		}
	}

	return nil
}

func (kv *keyValues) keysLocked() map[string]any {
	keys := make(map[string]any)

	for _, lr := range kv.log {
		if lr.Mt == Cut {
			delete(keys, lr.Id)
			continue
		}
		keys[lr.Id] = nil
	}

	return keys
}

func (kv *keyValues) Len() int {
	kv.mtx.Lock()
	defer kv.mtx.Unlock()
	kv.reloadForRead()
	return len(kv.keysLocked())
}

// Keys returns an iterator over the stored keys in sorted order.
// The iterator is a snapshot taken under the mutex at call time, not a live view of the store.
func (kv *keyValues) Keys() iter.Seq[string] {
	kv.mtx.Lock()
	defer kv.mtx.Unlock()
	kv.reloadForRead()
	keys := slices.Collect(maps.Keys(kv.keysLocked()))
	slices.Sort(keys)
	return func(yield func(string) bool) {
		for _, key := range keys {
			if !yield(key) {
				return
			}
		}
	}
}

func (kv *keyValues) hasLocked(key string) bool {
	for _, lr := range kv.log {
		if lr.Id == key && lr.Mt != Cut {
			return true
		}
	}
	return false
}

func (kv *keyValues) Has(key string) bool {
	kv.mtx.Lock()
	defer kv.mtx.Unlock()
	key, err := kv.validateKey(key)
	if err != nil {
		return false
	}
	kv.reloadForRead()
	return kv.hasLocked(key)
}

// Get opens the value file for the key and returns a ReadCloser for it. The
// caller holds a snapshot of the file at call time: a concurrent Set replaces
// the file, but this reader reads the old inode.
//
// The log is checked first: a key with no alive record — missing, or cut —
// is ErrKeyNotFound even if the file remains on disk (e.g. after a crash
// between the Cut steps). A file from a mid-flight Set is likewise not returned.
func (kv *keyValues) Get(key string) (io.ReadCloser, error) {
	key, err := kv.validateKey(key)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	kv.mtx.Lock()
	defer kv.mtx.Unlock()
	if kv.closed {
		return nil, ErrClosed
	}
	kv.reloadForRead()
	if !kv.hasLocked(key) {
		return nil, ErrKeyNotFound
	}
	rc, err := kv.root.Open(kv.valueFilename(key))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrKeyNotFound
		}
		slog.Error("kevlar: value open failed", "dir", kv.dir, "key", key, "err", err)
		return nil, err
	}
	slog.Debug("kevlar: get",
		"key", key,
		"duration_ms", time.Since(start).Milliseconds(),
	)
	return rc, nil
}

// Verify compares the current value file hash with the hash recorded in the log for the key.
// The hash is computed outside the store lock, so concurrent reads are not blocked.
// It is not transactional: a concurrent Set on another instance may change the file mid-check.
// Returns nil if they match, ErrKeyNotFound if the key is not stored, and ErrValueMismatch if
// the file is missing or its hash differs.
func (kv *keyValues) Verify(key string) error {
	key, err := kv.validateKey(key)
	if err != nil {
		return err
	}
	start := time.Now()
	kv.mtx.Lock()
	if kv.closed {
		kv.mtx.Unlock()
		return ErrClosed
	}
	if err := kv.loadLogRecords(); err != nil {
		kv.mtx.Unlock()
		slog.Error("kevlar: log load failed", "dir", kv.dir, "err", err)
		return err
	}

	var record *logRecord
	for _, lr := range slices.Backward(kv.log) {
		if lr.Id == key {
			record = lr
			break
		}
	}
	if record == nil || record.Mt == Cut {
		kv.mtx.Unlock()
		return ErrKeyNotFound
	}
	// the hash is computed outside the lock, so concurrent reads are not blocked
	rc, err := kv.root.Open(kv.valueFilename(key))
	kv.mtx.Unlock()
	if err != nil {
		slog.Warn("kevlar: verify file missing", "dir", kv.dir, "key", key)
		return ErrValueMismatch
	}
	defer rc.Close()

	hash, err := sha256Bytes(rc)
	if err != nil {
		slog.Error("kevlar: verify hash failed", "dir", kv.dir, "key", key, "err", err)
		return err
	}
	if !slices.Equal(hash, record.Hash) {
		slog.Warn("kevlar: verify mismatch", "dir", kv.dir, "key", key)
		return ErrValueMismatch
	}
	slog.Debug("kevlar: verify ok",
		"key", key,
		"duration_ms", time.Since(start).Milliseconds(),
	)
	return nil
}

// Set writes the value to storage if the value has changed since the last time it was written.
// This is validated with a SHA-256 hash that is stored in the log.
// The payload is streamed to a temp file while it is hashed; the temp file is moved
// into place only if the value changed, so large values are not buffered in memory.
//
// If another instance holds the store lock, Set returns ErrStoreLocked immediately —
// the payload is not written and no log record is written. Retry with backoff or
// handle the error.
func (kv *keyValues) Set(key string, reader io.Reader) error {
	key, err := kv.validateKey(key)
	if err != nil {
		return err
	}
	if reader == nil {
		return ErrNilReader
	}
	start := time.Now()
	if err := kv.acquireStoreLock(); err != nil {
		return err
	}
	defer kv.releaseStoreLock()
	// reload the log so concurrent instances on the same dir don't clobber each other's records
	if err := kv.loadLogRecords(); err != nil {
		slog.Error("kevlar: log load failed", "dir", kv.dir, "err", err)
		return err
	}

	// stream the payload to a temp file while hashing it; the temp file is
	// moved into place only if the value actually changed
	newName := kv.valueFilename(key) + newExt
	newFile, err := kv.createWriteOnlyFile(newName)
	if err != nil {
		slog.Error("kevlar: value write failed", "dir", kv.dir, "key", key, "err", err)
		return err
	}
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(newFile, hash), reader)
	if err != nil {
		newFile.Close()
		slog.Error("kevlar: value write failed", "dir", kv.dir, "key", key, "err", err)
		return err
	}
	if err = newFile.Sync(); err != nil {
		newFile.Close()
		slog.Error("kevlar: value write failed", "dir", kv.dir, "key", key, "err", err)
		return err
	}
	if err = newFile.Close(); err != nil {
		slog.Error("kevlar: value write failed", "dir", kv.dir, "key", key, "err", err)
		return err
	}

	hashBytes := hash.Sum(nil)
	currentHash := kv.currentHash(key)

	if slices.Equal(hashBytes, currentHash) && kv.valueFileIntact(key, size) {
		// the payload matches the log hash and the value file is intact:
		// discard the temp file and skip the write
		kv.root.Remove(newName)
		slog.Debug("kevlar: set skipped",
			"key", key,
			"deduped", true,
			"duration_ms", time.Since(start).Milliseconds(),
		)
		return nil
	}

	if err = kv.moveIntoPlace(newName, kv.valueFilename(key)); err != nil {
		slog.Error("kevlar: value write failed", "dir", kv.dir, "key", key, "err", err)
		return err
	}

	switch kv.hasLocked(key) {
	case true:
		err = kv.updateLogRecord(key, hashBytes)
	default:
		err = kv.createLogRecord(key, hashBytes)
	}
	if err != nil {
		slog.Error("kevlar: log record failed", "dir", kv.dir, "key", key, "err", err)
		return err
	}

	slog.Debug("kevlar: set",
		"key", key,
		"bytes", size,
		"deduped", false,
		"duration_ms", time.Since(start).Milliseconds(),
	)
	return nil
}

// Cut removes the value from storage in the following sequence of events:
// - Cut operation log value is added
// - stored value is removed
//
// If another instance holds the store lock, Cut returns ErrStoreLocked immediately —
// nothing is removed and no log record is written. Retry with backoff or handle the error.
func (kv *keyValues) Cut(key string) error {
	key, err := kv.validateKey(key)
	if err != nil {
		return err
	}
	start := time.Now()
	if err := kv.acquireStoreLock(); err != nil {
		return err
	}
	defer kv.releaseStoreLock()
	// reload the log so concurrent instances on the same dir don't clobber each other's records
	if err := kv.loadLogRecords(); err != nil {
		slog.Error("kevlar: log load failed", "dir", kv.dir, "err", err)
		return err
	}
	if !kv.hasLocked(key) {
		return nil
	}

	// write the Cut record first, then remove the value file: a crash
	// between the two leaves an orphan value file, which the startup
	// reconcile pass removes.
	// The old order left a live record with a missing file, which nothing could recover
	if err := kv.cutLogRecord(key); err != nil {
		slog.Error("kevlar: cut log failed", "dir", kv.dir, "key", key, "err", err)
		return err
	}

	absValueFilename := kv.valueFilename(key)
	if _, err := kv.root.Stat(absValueFilename); err == nil {
		if err = kv.root.Remove(absValueFilename); err != nil {
			slog.Error("kevlar: value remove failed", "dir", kv.dir, "key", key, "err", err)
			return err
		}
	}

	slog.Debug("kevlar: cut",
		"key", key,
		"duration_ms", time.Since(start).Milliseconds(),
	)
	return nil
}

// Since returns the effective mutation type per key for records at or after ts, filtered by
// the given mutation types. With no mutation types, all records are returned.
// The last matching record wins, so the returned set is a snapshot of the effective state.
func (kv *keyValues) Since(ts int64, mts ...MutationType) iter.Seq2[string, MutationType] {
	kv.mtx.Lock()
	defer kv.mtx.Unlock()
	kv.reloadForRead()
	results := make(map[string]MutationType)
	for _, lr := range kv.log {
		if lr.Ts >= ts && (len(mts) == 0 || slices.Contains(mts, lr.Mt)) {
			results[lr.Id] = lr.Mt
		}
	}
	return maps.All(results)
}

// LogModTime returns the log timestamp of the last record for the key, or
// UnknownModTime if the key has no records.
func (kv *keyValues) LogModTime(key string) int64 {
	kv.mtx.Lock()
	defer kv.mtx.Unlock()
	key, err := kv.validateKey(key)
	if err != nil {
		return UnknownModTime
	}
	kv.reloadForRead()
	for _, lr := range slices.Backward(kv.log) {
		if lr.Id == key {
			return lr.Ts
		}
	}
	return UnknownModTime
}

// FileModTime returns the value file's mtime in seconds, or UnknownModTime
// (without an error) if the key has no value file.
func (kv *keyValues) FileModTime(key string) (int64, error) {
	kv.mtx.Lock()
	defer kv.mtx.Unlock()
	if kv.closed {
		return UnknownModTime, ErrClosed
	}
	key, err := kv.validateKey(key)
	if err != nil {
		return UnknownModTime, err
	}
	if stat, err := kv.root.Stat(kv.valueFilename(key)); err == nil {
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
func (kv *keyValues) Close() error {
	kv.mtx.Lock()
	defer kv.mtx.Unlock()
	if kv.closed {
		return nil
	}
	kv.closed = true
	// best-effort: close both even on error
	err := kv.lockFile.Close()
	if rerr := kv.root.Close(); err == nil {
		err = errors.Join(rerr, err)
	}
	slog.Info("kevlar: closed", "dir", kv.dir)
	if err != nil {
		slog.Error("kevlar: close failed", "dir", kv.dir, "err", err)
	}
	return err
}
