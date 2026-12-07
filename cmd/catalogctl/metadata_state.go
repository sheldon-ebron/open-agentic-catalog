// Metadata state files retain one stable OS lock and guard complete-file replacement.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/open-agentic-catalog/open-agentic-catalog/internal/safeerr"
)

type metadataStateFile struct {
	directory    *metadataDirectory
	name         string
	lock         *os.File
	lockInfo     fs.FileInfo
	previous     []byte
	previousInfo fs.FileInfo
	planPath     string
	replace      func(string, string) error // Replaces a sibling only under the held lock and expected-content guard.
}

// readMetadataPrivate bounds a checked regular descriptor read and refuses unsafe existing modes.
func readMetadataPrivate(directory *metadataDirectory, name string, limit int) ([]byte, fs.FileInfo, error) {
	fail := safeerr.New("metadata: require unchanged bounded private regular files")
	expected, err := directory.root.Lstat(name)
	if err != nil || !expected.Mode().IsRegular() || expected.Mode().Perm() != 0600 || expected.Size() > int64(limit) || directory.check() != nil {
		return nil, nil, fail
	}
	file, err := directory.root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, fail
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(expected, opened) || opened.Mode().Perm() != 0600 || opened.Size() > int64(limit) {
		return nil, nil, fail
	}
	raw, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	after, statErr := file.Stat()
	current, currentErr := directory.root.Lstat(name)
	if err != nil || statErr != nil || currentErr != nil || !os.SameFile(opened, current) || !current.Mode().IsRegular() || current.Mode().Perm() != 0600 || opened.Size() != after.Size() || !opened.ModTime().Equal(after.ModTime()) || len(raw) > limit || len(raw) != int(after.Size()) || directory.check() != nil {
		return nil, nil, fail
	}
	return raw, current, nil
}

// readMetadataPlanFile safely opens a private plan without conflating receipt-relative lookup with CWD.
func readMetadataPlanFile(path string) (metadataPlanFile, error) {
	var empty metadataPlanFile
	directory, err := openMetadataDirectory(filepath.Dir(path), true)
	if err != nil {
		return empty, err
	}
	defer directory.close()
	raw, _, err := readMetadataPrivate(directory, filepath.Base(path), metadataMaxPlanBytes)
	if err != nil {
		return empty, err
	}
	return decodeMetadataPlan(raw)
}

// openMetadataState acquires the stable nonblocking lock before authoritative receipt handling.
// Fresh apply requires a new receipt; resume never creates or reconstructs one.
func openMetadataState(filename, planPath string, resume bool) (*metadataStateFile, error) {
	return openMetadataStateWithSync(filename, planPath, resume, syncMetadataRoot)
}

// openMetadataStateWithSync prepares receipt directories with one durability operation, then acquires the stable lock.
func openMetadataStateWithSync(filename, planPath string, resume bool, syncRoot func(*os.Root) error) (*metadataStateFile, error) {
	fail := safeerr.New("metadata: unsafe workflow files, existing apply receipt or active receipt writer")
	absolute, err := filepath.Abs(filename)
	if err != nil {
		return nil, fail
	}
	directory, err := openMetadataDirectoryWithSync(filepath.Dir(absolute), !resume, true, syncRoot)
	if err != nil {
		return nil, err
	}
	state := &metadataStateFile{directory: directory, name: filepath.Base(absolute), planPath: planPath, replace: directory.root.Rename}
	success := false
	defer func() {
		if !success {
			state.close()
		}
	}()
	if planPath != "" {
		state.planPath, err = filepath.Abs(planPath)
		if err != nil {
			return nil, fail
		}
		if _, err = readMetadataPlanFile(state.planPath); err != nil {
			return nil, err
		}
		if err = state.checkRoles(); err != nil {
			return nil, err
		}
	}
	lockName := state.name + ".lock"
	expected, err := directory.root.Lstat(lockName)
	if err != nil && !os.IsNotExist(err) {
		return nil, fail
	}
	if err == nil && (!expected.Mode().IsRegular() || expected.Mode().Perm() != 0600) {
		return nil, fail
	}
	state.lock, err = directory.root.OpenFile(lockName, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, fail
	}
	state.lockInfo, err = state.lock.Stat()
	if err != nil || !state.lockInfo.Mode().IsRegular() || state.lockInfo.Mode().Perm() != 0600 || expected != nil && !os.SameFile(expected, state.lockInfo) {
		return nil, fail
	}
	if syscall.Flock(int(state.lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return nil, fail
	}
	if state.checkLock() != nil || state.checkRoles() != nil {
		return nil, fail
	}
	if resume {
		raw, info, err := readMetadataPrivate(directory, state.name, metadataMaxReceiptBytes)
		if err != nil {
			return nil, err
		}
		state.previous, state.previousInfo = raw, info
	} else if _, err := directory.root.Lstat(state.name); !os.IsNotExist(err) {
		return nil, fail
	}
	success = true
	return state, nil
}

// close releases descriptors but never deletes the stable lock or recovery evidence.
func (state *metadataStateFile) close() {
	if state.lock != nil {
		_ = state.lock.Close()
	}
	if state.directory != nil {
		state.directory.close()
	}
}

// checkLock refuses replacement of the cooperative lock entry during this invocation.
func (state *metadataStateFile) checkLock() error {
	fail := safeerr.New("metadata: receipt lock identity changed")
	if state.lock == nil || state.directory.check() != nil {
		return fail
	}
	current, err := state.directory.root.Lstat(state.name + ".lock")
	if err != nil || !current.Mode().IsRegular() || current.Mode().Perm() != 0600 || !os.SameFile(state.lockInfo, current) {
		return fail
	}
	return nil
}

// checkRoles excludes equal names and existing inode aliases for the plan, receipt and lock.
func (state *metadataStateFile) checkRoles() error {
	fail := safeerr.New("metadata: plan, receipt and lock must be distinct regular file roles")
	paths := []string{filepath.Join(state.directory.path, state.name), filepath.Join(state.directory.path, state.name+".lock")}
	if state.planPath != "" {
		paths = append(paths, state.planPath)
	}
	infos := []fs.FileInfo{}
	for i, path := range paths {
		for _, earlier := range paths[:i] {
			if path == earlier {
				return fail
			}
		}
		directory, err := openMetadataDirectory(filepath.Dir(path), true)
		if err != nil {
			return err
		}
		info, err := directory.root.Lstat(filepath.Base(path))
		directory.close()
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
			return fail
		}
		for _, earlier := range infos {
			if os.SameFile(earlier, info) {
				return fail
			}
		}
		infos = append(infos, info)
	}
	return nil
}

// load verifies the original self-checksum before reading its referenced unchanged plan.
func (state *metadataStateFile) load() (metadataReceipt, metadataPlanFile, error) {
	var receipt metadataReceipt
	var plan metadataPlanFile
	if err := state.checkLock(); err != nil {
		return receipt, plan, err
	}
	file, err := decodeMetadataReceiptEnvelope(state.previous)
	if err != nil {
		return receipt, plan, err
	}
	state.planPath, err = metadataReferencedPlan(filepath.Join(state.directory.path, state.name), file.Receipt.PlanPath)
	if err != nil {
		return receipt, plan, err
	}
	if err = state.checkRoles(); err != nil {
		return receipt, plan, err
	}
	plan, err = readMetadataPlanFile(state.planPath)
	if err != nil {
		return receipt, plan, err
	}
	receipt, err = decodeMetadataReceipt(state.previous, plan)
	return receipt, plan, err
}

// checkPrevious detects external content or identity changes instead of overwriting them.
func (state *metadataStateFile) checkPrevious() error {
	if err := state.checkLock(); err != nil {
		return err
	}
	if err := state.checkRoles(); err != nil {
		return err
	}
	if state.previous == nil {
		if _, err := state.directory.root.Lstat(state.name); os.IsNotExist(err) {
			return nil
		}
	} else {
		raw, info, err := readMetadataPrivate(state.directory, state.name, metadataMaxReceiptBytes)
		if err == nil && os.SameFile(info, state.previousInfo) && bytes.Equal(raw, state.previous) {
			return nil
		}
	}
	return safeerr.New("metadata: receipt changed outside this invocation; original evidence was not replaced")
}

// save confirms complete write/sync/close/publication/directory-sync before advancing its saved reference.
// An ambiguous failure can leave a complete file; callers stop without dispatch or rollback.
func (state *metadataStateFile) save(ctx context.Context, receipt metadataReceipt, plan metadataPlanFile) error {
	raw, err := encodeMetadataReceipt(receipt, plan)
	if err != nil {
		return err
	}
	if err := state.checkPlan(plan); err != nil {
		return err
	}
	if err = metadataContextError(ctx); err != nil {
		return err
	}
	if err = state.checkPrevious(); err != nil {
		return err
	}
	fail := safeerr.New("metadata: receipt persistence not confirmed; stop and resume only from the original evidence")
	if state.previous == nil {
		destination := metadataDestination{directory: state.directory, name: state.name}
		if err = destination.save(ctx, raw); err != nil {
			return fail
		}
	} else {
		var suffix [12]byte
		if _, err = rand.Read(suffix[:]); err != nil {
			return fail
		}
		name := ".metadata-state-" + hex.EncodeToString(suffix[:]) + ".tmp"
		root := state.directory.root
		temp, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
		if err != nil {
			return fail
		}
		expected, statErr := temp.Stat()
		defer func() {
			_ = temp.Close()
			if expected != nil {
				if current, err := root.Lstat(name); err == nil && os.SameFile(expected, current) {
					_ = root.Remove(name)
				}
			}
		}()
		if statErr != nil || !expected.Mode().IsRegular() || expected.Mode().Perm() != 0600 || writeMetadataTemporary(temp, raw) != nil {
			return fail
		}
		current, err := root.Lstat(name)
		if err != nil || !current.Mode().IsRegular() || current.Mode().Perm() != 0600 || !os.SameFile(expected, current) || current.Size() != int64(len(raw)) {
			return fail
		}
		if err = metadataContextError(ctx); err != nil {
			return err
		}
		if err = state.checkPrevious(); err != nil {
			return err
		}
		if state.replace(name, state.name) != nil {
			return fail
		}
		if state.directory.syncDirectory() != nil {
			return fail
		}
	}
	saved, info, err := readMetadataPrivate(state.directory, state.name, metadataMaxReceiptBytes)
	if err != nil || !bytes.Equal(saved, raw) || state.checkLock() != nil {
		return fail
	}
	state.previous, state.previousInfo = raw, info
	return nil
}

// checkPlan refuses changed or missing frozen inputs even for read-only acknowledged verification.
func (state *metadataStateFile) checkPlan(plan metadataPlanFile) error {
	current, err := readMetadataPlanFile(state.planPath)
	if err != nil {
		return err
	}
	if current.Digest != plan.Digest {
		return safeerr.New("metadata: referenced frozen plan changed")
	}
	return nil
}
