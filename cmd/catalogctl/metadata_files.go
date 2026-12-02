// Metadata files use checked directory handles and private no-overwrite publication.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/safeerr"
)

type metadataDirectory struct {
	root          *os.Root
	path          string
	info          fs.FileInfo
	private       bool
	syncDirectory func() error // Confirms publication through the pinned directory handle.
}

// openMetadataDirectory opens an existing checked path without creation or sync; callers own the handle.
func openMetadataDirectory(path string, private bool) (*metadataDirectory, error) {
	return openMetadataDirectoryWithSync(path, false, private, syncMetadataRoot)
}

// openMetadataDirectoryWithSync binds one filesystem sync operation to a checked preparation walk.
func openMetadataDirectoryWithSync(path string, create, private bool, syncRoot func(*os.Root) error) (*metadataDirectory, error) {
	fail := safeerr.New("metadata: require checked directories without symlink ancestors and a private output parent")
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, fail
	}
	root, err := os.OpenRoot(string(filepath.Separator))
	if err != nil {
		return nil, fail
	}
	closeFailure := func() (*metadataDirectory, error) { _ = root.Close(); return nil, fail }
	components := strings.Split(strings.TrimPrefix(absolute, string(filepath.Separator)), string(filepath.Separator))
	for _, part := range components {
		if part == "" {
			continue
		}
		before, err := root.Lstat(part)
		if os.IsNotExist(err) && create {
			if err = root.Mkdir(part, 0700); err != nil {
				return closeFailure()
			}
			before, err = root.Lstat(part)
		}
		if err != nil || !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
			return closeFailure()
		}
		next, err := root.OpenRoot(part)
		if err != nil {
			return closeFailure()
		}
		opened, openedErr := next.Stat(".")
		after, afterErr := root.Lstat(part)
		if openedErr != nil || afterErr != nil || !after.IsDir() || after.Mode()&os.ModeSymlink != 0 || !os.SameFile(before, opened) || !os.SameFile(after, opened) {
			_ = next.Close()
			return closeFailure()
		}
		if create {
			// Existing entries are confirmed too: an earlier failed preparation
			// can leave visible directories whose parent links were never synced.
			if syncRoot(next) != nil || syncRoot(root) != nil {
				_ = next.Close()
				_ = root.Close()
				return nil, safeerr.New("metadata: directory durability not confirmed; created directories may remain")
			}
			after, err = root.Lstat(part)
			if err != nil || !after.IsDir() || after.Mode()&os.ModeSymlink != 0 || !os.SameFile(opened, after) {
				_ = next.Close()
				return closeFailure()
			}
		}
		_ = root.Close()
		root = next
	}
	info, err := root.Stat(".")
	if err != nil || !info.IsDir() || private && info.Mode().Perm()&0077 != 0 {
		return closeFailure()
	}
	directory := &metadataDirectory{root: root, path: absolute, info: info, private: private}
	directory.syncDirectory = func() error { return syncMetadataRoot(directory.root) }
	return directory, nil
}

// syncMetadataRoot checks sync and close of a descriptor opened through a pinned directory root.
func syncMetadataRoot(root *os.Root) error {
	file, err := root.Open(".")
	if err != nil {
		return err
	}
	syncErr := file.Sync()
	closeErr := file.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

// close releases the pinned directory handle without removing caller data.
func (d *metadataDirectory) close() { _ = d.root.Close() }

// check reopens the path and refuses a changed directory identity or unsafe immediate-parent permissions.
func (d *metadataDirectory) check() error {
	current, err := openMetadataDirectory(d.path, d.private)
	if err != nil {
		return err
	}
	defer current.close()
	pinned, err := d.root.Stat(".")
	if err != nil || !os.SameFile(d.info, current.info) || !os.SameFile(d.info, pinned) || d.private && pinned.Mode().Perm()&0077 != 0 {
		return safeerr.New("metadata: containing directory changed identity or permissions")
	}
	return nil
}

type metadataDestination struct {
	directory *metadataDirectory
	name      string
}

// openMetadataDestination pins a private parent and checks a fresh name without reserving it.
// Callers close the handle; save enforces no replacement even if the name appears later.
func openMetadataDestination(filename string) (*metadataDestination, error) {
	return openMetadataDestinationWithSync(filename, syncMetadataRoot)
}

// openMetadataDestinationWithSync prepares a fresh plan destination with a directory-durability operation.
func openMetadataDestinationWithSync(filename string, syncRoot func(*os.Root) error) (*metadataDestination, error) {
	absolute, err := filepath.Abs(filename)
	if err != nil {
		return nil, safeerr.New("metadata: invalid plan destination")
	}
	directory, err := openMetadataDirectoryWithSync(filepath.Dir(absolute), true, true, syncRoot)
	if err != nil {
		return nil, err
	}
	name := filepath.Base(absolute)
	if _, err := directory.root.Lstat(name); !os.IsNotExist(err) {
		directory.close()
		return nil, safeerr.New("metadata: plan requires a new destination; existing entries are never replaced")
	}
	return &metadataDestination{directory: directory, name: name}, nil
}

// close releases the pinned directory handle without removing caller data.
func (d *metadataDestination) close() { d.directory.close() }

type metadataTemporary interface {
	io.Writer
	Sync() error
	Close() error
}

// writeMetadataTemporary requires a caller-owned temporary file and checks write, sync and close.
// The caller retains cleanup ownership on failure.
func writeMetadataTemporary(file metadataTemporary, raw []byte) error {
	n, err := file.Write(raw)
	if err != nil {
		return err
	}
	if n != len(raw) {
		return io.ErrShortWrite
	}
	if err := file.Sync(); err != nil {
		return err
	}
	return file.Close()
}

// save requires encoded bounded plan bytes and an open destination.
// It syncs and atomically publishes without replacement; later failures can leave
// a complete final file, which must not be deleted as rollback.
func (d *metadataDestination) save(ctx context.Context, raw []byte) error {
	fail := safeerr.New("metadata: cannot durably create plan; a complete file may exist, so inspect the destination before retrying")
	if err := metadataContextError(ctx); err != nil {
		return err
	}
	if len(raw) == 0 || len(raw) > metadataMaxPlanBytes || d.directory.check() != nil {
		return fail
	}
	var suffix [12]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return fail
	}
	name := ".metadata-plan-" + hex.EncodeToString(suffix[:]) + ".tmp"
	root := d.directory.root
	temp, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return fail
	}
	expected, statErr := temp.Stat()
	defer func() {
		_ = temp.Close()
		if expected != nil {
			if actual, err := root.Lstat(name); err == nil && os.SameFile(expected, actual) {
				_ = root.Remove(name)
			}
		}
	}()
	if statErr != nil || !expected.Mode().IsRegular() || expected.Mode().Perm() != 0600 {
		return fail
	}
	if writeMetadataTemporary(temp, raw) != nil {
		return fail
	}
	current, err := root.Lstat(name)
	if err != nil || !current.Mode().IsRegular() || current.Mode().Perm() != 0600 || !os.SameFile(expected, current) || current.Size() != int64(len(raw)) || d.directory.check() != nil {
		return fail
	}
	if err := metadataContextError(ctx); err != nil {
		return err
	}
	// Hard-link publication is atomic and refuses every existing destination,
	// including a path that appears after preparation. Never use plain Rename.
	if root.Link(name, d.name) != nil {
		return fail
	}
	final, err := root.Lstat(d.name)
	if err != nil || !final.Mode().IsRegular() || final.Mode().Perm() != 0600 || !os.SameFile(expected, final) {
		return fail
	}
	if root.Remove(name) != nil {
		return fail
	}
	if d.directory.syncDirectory() != nil || d.directory.check() != nil {
		return fail
	}
	return nil
}

// readMetadataSelection bounds a regular-file read through checked identities without following symlinks.
// Callers must still decode and validate the selection controls.
func readMetadataSelection(filename string) ([]byte, error) {
	fail := safeerr.New("metadata: selection must be a bounded regular file without symlink ancestors")
	absolute, err := filepath.Abs(filename)
	if err != nil {
		return nil, fail
	}
	directory, err := openMetadataDirectory(filepath.Dir(absolute), false)
	if err != nil {
		return nil, fail
	}
	defer directory.close()
	name := filepath.Base(absolute)
	expected, err := directory.root.Lstat(name)
	if err != nil || !expected.Mode().IsRegular() || expected.Size() > metadataMaxSelectionBytes {
		return nil, fail
	}
	file, err := directory.root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fail
	}
	defer func() { _ = file.Close() }()
	opened, openedErr := file.Stat()
	actual, actualErr := directory.root.Lstat(name)
	if openedErr != nil || actualErr != nil || !actual.Mode().IsRegular() || !os.SameFile(expected, opened) || !os.SameFile(actual, opened) || opened.Size() > metadataMaxSelectionBytes || directory.check() != nil {
		return nil, fail
	}
	raw, err := io.ReadAll(io.LimitReader(file, metadataMaxSelectionBytes+1))
	after, afterErr := directory.root.Lstat(name)
	if err != nil || len(raw) > metadataMaxSelectionBytes || afterErr != nil || !after.Mode().IsRegular() || !os.SameFile(expected, after) || directory.check() != nil {
		return nil, fail
	}
	return raw, nil
}
