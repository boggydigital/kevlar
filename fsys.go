//go:build unix

package kevlar

import (
	"io"
	"os"
)

// file is a single open filesystem object. It is the handle returned by the fs
// implementation for Open and OpenFile.
type file interface {
	io.ReadWriteCloser
	Sync() error
	Stat() (os.FileInfo, error)
}

// fsys is the filesystem boundary of the store. Production wraps *os.Root, so
// confinement to the store directory is unchanged; tests swap in an injection
// wrapper to fail specific operations.
type fsys interface {
	// OpenFile opens a file, creating it if necessary.
	OpenFile(name string, flag int, perm os.FileMode) (file, error)
	// Open opens a file for reading.
	Open(name string) (file, error)
	// Stat returns the FileInfo for a path in the store directory.
	Stat(name string) (os.FileInfo, error)
	// Rename atomically moves a file within the store directory.
	Rename(oldName, newName string) error
	// Remove deletes a file from the store directory.
	Remove(name string) error
	// ReadDir lists the entries in the store directory.
	ReadDir() ([]os.DirEntry, error)
	// SyncDir fsyncs the store directory so renames are durable.
	SyncDir() error
	// Close releases the filesystem handle. Called by Store.Close.
	Close() error
}

// rootFsys is the production fsys: it wraps *os.Root, so every operation is
// confined to the store directory.
type rootFsys struct {
	root *os.Root
}

func (f *rootFsys) OpenFile(name string, flag int, perm os.FileMode) (file, error) {
	return f.root.OpenFile(name, flag, perm)
}

func (f *rootFsys) Open(name string) (file, error) {
	return f.root.Open(name)
}

func (f *rootFsys) Stat(name string) (os.FileInfo, error) {
	return f.root.Stat(name)
}

func (f *rootFsys) Rename(oldName, newName string) error {
	return f.root.Rename(oldName, newName)
}

func (f *rootFsys) Remove(name string) error {
	return f.root.Remove(name)
}

func (f *rootFsys) ReadDir() ([]os.DirEntry, error) {
	d, err := f.root.Open(".")
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return d.ReadDir(-1)
}

func (f *rootFsys) SyncDir() error {
	d, err := f.root.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (f *rootFsys) Close() error {
	return f.root.Close()
}
