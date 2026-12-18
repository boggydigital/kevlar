//go:build unix

package kevlar

import (
	"errors"
	"os"
)

// errCrash is the sentinel panic value used by the crash harness.
var errCrash = errors.New("kevlar: simulated crash")

// flakyFsys wraps a real fsys and fails or crashes specific operations.
// In fail mode, the Nth call of kind returns err instead of executing.
// In crash mode, the Nth operation panics before (or after, if crashAfter)
// executing it. kind may be empty, in which case every operation counts.
type flakyFsys struct {
	inner      fsys
	mode       string // "fail" or "crash"
	kind       string // optional: "stat", "open", "openfile", "rename", "remove", "syncdir", "write", "syncfile"
	at         int    // 1-indexed call number to hit
	crashAfter bool   // crash mode: panic after executing the operation
	err        error  // fail mode: the error to return
	count      int
}

func (f *flakyFsys) check(kind string) error {
	if f.kind != "" && f.kind != kind {
		return nil
	}
	f.count++
	if f.count != f.at {
		return nil
	}
	if f.mode == "crash" {
		if !f.crashAfter {
			panic(errCrash)
		}
		return nil
	}
	return f.err
}

func (f *flakyFsys) post(kind string) {
	if f.kind != "" && f.kind != kind {
		return
	}
	if f.mode == "crash" && f.crashAfter && f.count == f.at {
		panic(errCrash)
	}
}

func (f *flakyFsys) OpenFile(name string, flag int, perm os.FileMode) (file, error) {
	if err := f.check("openfile"); err != nil {
		return nil, err
	}
	inner, err := f.inner.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &failFile{inner: inner, fs: f}, nil
}

func (f *flakyFsys) Open(name string) (file, error) {
	if err := f.check("open"); err != nil {
		return nil, err
	}
	inner, err := f.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &failFile{inner: inner, fs: f}, nil
}

func (f *flakyFsys) Stat(name string) (os.FileInfo, error) {
	if err := f.check("stat"); err != nil {
		return nil, err
	}
	stat, err := f.inner.Stat(name)
	f.post("stat")
	return stat, err
}

func (f *flakyFsys) Rename(oldName, newName string) error {
	if err := f.check("rename"); err != nil {
		return err
	}
	err := f.inner.Rename(oldName, newName)
	f.post("rename")
	return err
}

func (f *flakyFsys) Remove(name string) error {
	if err := f.check("remove"); err != nil {
		return err
	}
	err := f.inner.Remove(name)
	f.post("remove")
	return err
}

func (f *flakyFsys) ReadDir() ([]os.DirEntry, error) {
	if err := f.check("readdir"); err != nil {
		return nil, err
	}
	entries, err := f.inner.ReadDir()
	f.post("readdir")
	return entries, err
}

func (f *flakyFsys) SyncDir() error {
	if err := f.check("syncdir"); err != nil {
		return err
	}
	err := f.inner.SyncDir()
	f.post("syncdir")
	return err
}

func (f *flakyFsys) Close() error {
	return f.inner.Close()
}

// failFile wraps a file and counts write/sync calls.
type failFile struct {
	inner file
	fs    *flakyFsys
}

func (f *failFile) Read(p []byte) (int, error) {
	return f.inner.Read(p)
}

func (f *failFile) Close() error {
	return f.inner.Close()
}

func (f *failFile) Sync() error {
	if err := f.fs.check("syncfile"); err != nil {
		return err
	}
	err := f.inner.Sync()
	f.fs.post("syncfile")
	return err
}

func (f *failFile) Stat() (os.FileInfo, error) {
	return f.inner.Stat()
}

func (f *failFile) Write(p []byte) (int, error) {
	if err := f.fs.check("write"); err != nil {
		return 0, err
	}
	n, err := f.inner.Write(p)
	f.fs.post("write")
	return n, err
}
