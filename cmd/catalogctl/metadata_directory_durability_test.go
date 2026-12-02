// Metadata directory durability tests cover pathname barriers before plan publication or mutation.
package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"syscall"
	"testing"
)

type metadataDirectorySyncProbe struct {
	base   string
	first  string
	second string
	active bool
	failAt int
	events []string
}

// sync records the new hierarchy's child/parent barriers, then uses the real checked descriptor unless this stage fails.
func (probe *metadataDirectorySyncProbe) sync(root *os.Root) error {
	actual, err := root.Stat(".")
	if err != nil {
		return err
	}
	label := ""
	for _, entry := range []struct{ path, label string }{{probe.base, "base"}, {probe.first, "first"}, {probe.second, "second"}} {
		expected, err := os.Stat(entry.path)
		if err == nil && os.SameFile(actual, expected) {
			label = entry.label
			break
		}
	}
	if label == "first" {
		probe.active = true
	}
	if probe.active && label != "" {
		probe.events = append(probe.events, label)
		if len(probe.events) == probe.failAt {
			return syscall.EIO
		}
	}
	return syncMetadataRoot(root)
}

// metadataDirectoryDurabilityFixture owns an existing frozen plan and an unrelated original receipt to prove failures do not overwrite evidence.
func metadataDirectoryDurabilityFixture(t *testing.T, role string) (*metadataExecutionFixture, *metadataDirectorySyncProbe, string) {
	t.Helper()
	fixture := metadataTestExecution(t, "")
	base := filepath.Join(fixture.state.directory.path, "prepare-"+role)
	if err := os.Mkdir(base, 0700); err != nil {
		t.Fatal(err)
	}
	first := filepath.Join(base, "new-parent")
	second := filepath.Join(first, "new-leaf")
	return fixture, &metadataDirectorySyncProbe{base: base, first: first, second: second}, filepath.Join(second, role+".json")
}

// metadataPrepareDurabilityRole uses the actual output constructors; successful receipt preparation can then proceed through the normal executor.
func metadataPrepareDurabilityRole(t *testing.T, fixture *metadataExecutionFixture, role, path string, syncRoot func(*os.Root) error, dispatch bool) error {
	t.Helper()
	if role == "plan" {
		destination, err := openMetadataDestinationWithSync(path, syncRoot)
		if err != nil {
			return err
		}
		defer destination.close()
		raw, err := encodeMetadataPlan(fixture.plan.Plan)
		if err != nil {
			t.Fatal(err)
		}
		return destination.save(t.Context(), raw)
	}
	state, err := openMetadataStateWithSync(path, fixture.state.planPath, false, syncRoot)
	if err != nil {
		return err
	}
	defer state.close()
	reference, err := filepath.Rel(state.directory.path, state.planPath)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := newMetadataReceipt(fixture.plan, reference)
	if err != nil {
		t.Fatal(err)
	}
	if err = state.save(t.Context(), receipt, fixture.plan); err != nil {
		return err
	}
	if dispatch {
		_, err = executeMetadata(context.Background(), fixture.session, fixture.plan, &receipt, state)
	}
	return err
}

// TestMetadataNewDirectoryDurabilityOrder establishes each child and its parent entry before an output is considered saved.
func TestMetadataNewDirectoryDurabilityOrder(t *testing.T) {
	for _, role := range []string{"plan", "receipt"} {
		t.Run(role, func(t *testing.T) {
			fixture, probe, path := metadataDirectoryDurabilityFixture(t, role)
			if err := metadataPrepareDurabilityRole(t, fixture, role, path, probe.sync, false); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(probe.events, []string{"first", "base", "second", "first"}) {
				t.Fatal("missing or out-of-order child/parent preparation barriers", probe.events)
			}
			for _, directory := range []string{probe.first, probe.second} {
				info, err := os.Stat(directory)
				if err != nil || info.Mode().Perm() != 0700 {
					t.Fatal("new private directory changed permissions", err)
				}
			}
			raw, err := os.ReadFile(path) // #nosec G304 -- Inspect only the invocation-owned published plan/receipt.
			if err != nil {
				t.Fatal(err)
			}
			if role == "plan" {
				if _, err = decodeMetadataPlan(raw); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err = decodeMetadataReceipt(raw, fixture.plan); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// TestMetadataNewDirectorySyncFailureStopsPreparation fails every new-component barrier before any plan/state publication or POST.
func TestMetadataNewDirectorySyncFailureStopsPreparation(t *testing.T) {
	for _, role := range []string{"plan", "receipt"} {
		for _, stage := range []int{1, 2, 3, 4} {
			t.Run(role+"-stage-"+strconv.Itoa(stage), func(t *testing.T) {
				fixture, probe, path := metadataDirectoryDurabilityFixture(t, role)
				probe.failAt = stage
				originalPath := filepath.Join(fixture.state.directory.path, fixture.state.name)
				before, err := os.ReadFile(originalPath) // #nosec G304 -- Snapshot only the invocation-owned original receipt.
				if err != nil {
					t.Fatal(err)
				}
				original := fixture.session.client.Transport
				posts := 0
				fixture.session.client.Transport = catalogctlRoundTripFunc(func(request *http.Request) (*http.Response, error) {
					if request.Method == http.MethodPost {
						posts++
						return nil, errors.New("unexpected dispatch after preparation fault")
					}
					return original.RoundTrip(request)
				})
				err = metadataPrepareDurabilityRole(t, fixture, role, path, probe.sync, true)
				if err == nil || len(probe.events) != stage || posts != 0 {
					t.Fatal("failed preparation permitted output or mutation", err, probe.events, posts)
				}
				if _, err = os.Stat(path); !os.IsNotExist(err) {
					t.Fatal("failed directory preparation published an output", err)
				}
				after, err := os.ReadFile(originalPath) // #nosec G304 -- Verify the owned receipt was not changed by failed preparation.
				if err != nil || string(before) != string(after) {
					t.Fatal("unrelated original receipt was overwritten", err)
				}
				for _, directory := range []string{probe.first, probe.second} {
					if info, err := os.Stat(directory); err == nil && info.Mode().Perm() != 0700 {
						t.Fatal("ambiguous directory permissions changed")
					}
				}
			})
		}
	}
}

// TestMetadataDirectoryRetryReconfirmsUncertainLinks never assumes that a visible directory left by a failed sync was already durable.
func TestMetadataDirectoryRetryReconfirmsUncertainLinks(t *testing.T) {
	for _, role := range []string{"plan", "receipt"} {
		t.Run(role, func(t *testing.T) {
			fixture, probe, path := metadataDirectoryDurabilityFixture(t, role)
			probe.failAt = 2
			if err := metadataPrepareDurabilityRole(t, fixture, role, path, probe.sync, false); err == nil {
				t.Fatal("parent sync fault ignored")
			}
			if _, err := os.Stat(probe.first); err != nil {
				t.Fatal("failed preparation erased ambiguous created directory", err)
			}
			retry := &metadataDirectorySyncProbe{base: probe.base, first: probe.first, second: probe.second, failAt: 2}
			if err := metadataPrepareDurabilityRole(t, fixture, role, path, retry.sync, false); err == nil || len(retry.events) != 2 {
				t.Fatal("retry skipped the unconfirmed existing parent entry", err, retry.events)
			}
			final := &metadataDirectorySyncProbe{base: probe.base, first: probe.first, second: probe.second}
			if err := metadataPrepareDurabilityRole(t, fixture, role, path, final.sync, false); err != nil {
				t.Fatal("healthy retry failed", err)
			}
			if !reflect.DeepEqual(final.events, []string{"first", "base", "second", "first"}) {
				t.Fatal("healthy retry did not re-establish the full directory chain", final.events)
			}
		})
	}
}

// TestMetadataReadOnlyDirectoryWalkDoesNotSync keeps ordinary plan/receipt reads independent of writable-preparation barriers.
func TestMetadataReadOnlyDirectoryWalkDoesNotSync(t *testing.T) {
	_, planPath, _ := metadataTestWorkflow(t)
	calls := 0
	directory, err := openMetadataDirectoryWithSync(filepath.Dir(planPath), false, true, func(*os.Root) error { calls++; return syscall.EIO })
	if err != nil {
		t.Fatal(err)
	}
	defer directory.close()
	if calls != 0 {
		t.Fatal("read-only open introduced directory writes", calls)
	}
}

// TestMetadataDirectoryReplacementDuringSyncIsRefused rechecks a component after durability I/O before continuing through its pinned handle.
func TestMetadataDirectoryReplacementDuringSyncIsRefused(t *testing.T) {
	fixture, probe, path := metadataDirectoryDurabilityFixture(t, "plan")
	replaced := false
	syncRoot := func(root *os.Root) error {
		if err := probe.sync(root); err != nil {
			return err
		}
		if !replaced && len(probe.events) == 2 {
			replaced = true
			if err := os.Rename(probe.first, probe.first+".old"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(probe.first, 0700); err != nil {
				t.Fatal(err)
			}
		}
		return nil
	}
	if err := metadataPrepareDurabilityRole(t, fixture, "plan", path, syncRoot, false); err == nil || !replaced {
		t.Fatal("component replacement during sync was accepted", err, replaced)
	}
	if _, err := os.Stat(filepath.Join(probe.first+".old", filepath.Base(probe.second))); !os.IsNotExist(err) {
		t.Fatal("preparation continued into a detached replaced component", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("replacement caused a plan publication", err)
	}
}
