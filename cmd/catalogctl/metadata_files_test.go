// Metadata file units exercise owned temporary paths and persistence failures.
package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// TestMetadataPrivatePlanPublication requires a complete private plan, no overwrite and owned temporary-file cleanup.
func TestMetadataPrivatePlanPublication(t *testing.T) {
	raw, err := encodeMetadataPlan(metadataTestPlan(t))
	if err != nil {
		t.Fatal(err)
	}
	root := canonicalTempDir(t)
	filename := filepath.Join(root, "private", "nested", "plan.json")
	destination, err := openMetadataDestination(filename)
	if err != nil {
		t.Fatal(err)
	}
	defer destination.close()
	if err := destination.save(t.Context(), raw); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(filename) // #nosec G304 -- Invocation-owned private publication fixture.
	if err != nil || !bytes.Equal(saved, raw) {
		t.Fatal("plan changed", err)
	}
	info, err := os.Stat(filename)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("plan not private", err)
	}
	parent, err := os.Stat(filepath.Dir(filename))
	if err != nil || parent.Mode().Perm() != 0700 {
		t.Fatal("parent not private", err)
	}
	if _, err := decodeMetadataPlan(saved); err != nil {
		t.Fatal(err)
	}
	if _, err := openMetadataDestination(filename); err == nil {
		t.Fatal("existing output accepted")
	}
	if err := destination.save(t.Context(), []byte("replacement")); err == nil {
		t.Fatal("destination overwritten")
	}
	saved, _ = os.ReadFile(filename) // #nosec G304 -- Re-read only the owned publication fixture.
	if !bytes.Equal(saved, raw) {
		t.Fatal("existing plan was overwritten")
	}
	entries, err := os.ReadDir(filepath.Dir(filename))
	if err != nil || len(entries) != 1 {
		t.Fatal("temporary sibling leaked", entries, err)
	}
}

// TestMetadataPlanDestinationAppearsAndParentChanges protects racing destinations and changed parents, including cancellation.
func TestMetadataPlanDestinationAppearsAndParentChanges(t *testing.T) {
	for _, fault := range []string{"destination appears", "parent replaced", "canceled"} {
		t.Run(fault, func(t *testing.T) {
			parent := filepath.Join(canonicalTempDir(t), "private")
			name := filepath.Join(parent, "plan.json")
			destination, err := openMetadataDestination(name)
			if err != nil {
				t.Fatal(err)
			}
			defer destination.close()
			ctx := t.Context()
			switch fault {
			case "destination appears":
				if err := os.WriteFile(name, []byte("keep"), 0600); err != nil {
					t.Fatal(err)
				}
			case "parent replaced":
				if err := os.Rename(parent, parent+"-old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(parent, 0700); err != nil {
					t.Fatal(err)
				}
			case "canceled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			if err := destination.save(ctx, []byte("new")); err == nil {
				t.Fatal("unsafe publication accepted")
			}
			if fault == "destination appears" {
				saved, _ := os.ReadFile(name) // #nosec G304 -- Invocation-owned racing destination must remain unchanged.
				if string(saved) != "keep" {
					t.Fatal("racing destination overwritten")
				}
			} else if _, err := os.Stat(name); !os.IsNotExist(err) {
				t.Fatal("refused publication created file")
			}
		})
	}
}

// TestMetadataPathAndSelectionSafety refuses unsafe paths without chmod, symlink traversal or unbounded reads.
func TestMetadataPathAndSelectionSafety(t *testing.T) {
	root := canonicalTempDir(t)
	unsafe := filepath.Join(root, "public")
	// #nosec G301 -- Deliberately public parent is a rejection fixture.
	if err := os.Mkdir(unsafe, 0755); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- Force the unsafe fixture mode despite the caller umask.
	if err := os.Chmod(unsafe, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := openMetadataDestination(filepath.Join(unsafe, "plan.json")); err == nil {
		t.Fatal("public parent accepted")
	}
	info, _ := os.Stat(unsafe)
	if info.Mode().Perm() != 0755 {
		t.Fatal("silently changed existing permissions")
	}
	private := filepath.Join(root, "private")
	if err := os.Mkdir(private, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(private, link); err != nil {
		t.Fatal(err)
	}
	if _, err := openMetadataDestination(filepath.Join(link, "plan.json")); err == nil {
		t.Fatal("symlink ancestor accepted")
	}
	selection := filepath.Join(private, "selection.json")
	raw := []byte(`{"format":1,"items":[{"listingId":"` + metadataTestID(1) + `"}]}`)
	if err := os.WriteFile(selection, raw, 0600); err != nil {
		t.Fatal(err)
	}
	saved, err := readMetadataSelection(selection)
	if err != nil || !bytes.Equal(saved, raw) {
		t.Fatal("safe selection refused", err)
	}
	if _, err := readMetadataSelection(filepath.Join(link, "selection.json")); err == nil {
		t.Fatal("symlink selection ancestor accepted")
	}
	fileLink := filepath.Join(private, "alias.json")
	if err := os.Symlink(selection, fileLink); err != nil {
		t.Fatal(err)
	}
	if _, err := readMetadataSelection(fileLink); err == nil {
		t.Fatal("selection symlink accepted")
	}
	if _, err := openMetadataDestination(fileLink); err == nil {
		t.Fatal("output symlink accepted")
	}
	if _, err := openMetadataDestination(private); err == nil {
		t.Fatal("directory output accepted")
	}
	if err := os.WriteFile(selection, bytes.Repeat([]byte(" "), metadataMaxSelectionBytes+1), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readMetadataSelection(selection); err == nil {
		t.Fatal("unbounded selection read")
	}
}

type metadataFaultFile struct {
	stage string
	calls []string
}

// Write injects temporary-file errors or a short write and records operation order.
func (f *metadataFaultFile) Write(raw []byte) (int, error) {
	f.calls = append(f.calls, "write")
	if f.stage == "write" {
		return 0, errors.New("private")
	}
	if f.stage == "short" {
		return len(raw) - 1, nil
	}
	return len(raw), nil
}

// Sync injects a durability failure without filesystem or network effects.
func (f *metadataFaultFile) Sync() error {
	f.calls = append(f.calls, "sync")
	if f.stage == "sync" {
		return errors.New("private")
	}
	return nil
}

// Close injects a close failure so it cannot be treated as successful publication.
func (f *metadataFaultFile) Close() error {
	f.calls = append(f.calls, "close")
	if f.stage == "close" {
		return errors.New("private")
	}
	return nil
}

// TestMetadataCompleteTemporaryWrite requires checked write/sync/close completion before publication can proceed.
func TestMetadataCompleteTemporaryWrite(t *testing.T) {
	for _, stage := range []string{"", "write", "short", "sync", "close"} {
		f := &metadataFaultFile{stage: stage}
		err := writeMetadataTemporary(f, []byte("complete"))
		if (err == nil) != (stage == "") {
			t.Fatal("persistence failure ignored", stage)
		}
		if stage == "" && len(f.calls) != 3 {
			t.Fatal("write/sync/close incomplete")
		}
		if stage == "short" && !errors.Is(err, io.ErrShortWrite) {
			t.Fatal("short write ignored")
		}
	}
}
