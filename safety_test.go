// Segment limits and recovery errors that must not lose data.

package blockfile

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"testing"
)

// The largest block and its header must fit in one segment.
func TestSegmentLimits(t *testing.T) {
	for _, undo := range []bool{false, true} {
		if f := openFamily(t, t.TempDir(), undo); f.limit != 536870912 || !f.valid(Ref{Length: 285212672}) {
			t.Fatal(undo, f.limit)
		}
	}
}

// A record that ends past the limit could never be read again.
func TestRotationBoundary(t *testing.T) {
	for _, spare := range []uint64{0, 1} {
		f := openFamily(t, t.TempDir(), false)
		first := appendRecord(t, f, "first")
		f.limit = first.End() + HeaderSize + uint64(len("second")) - spare
		ref := appendRecord(t, f, "second")
		want := Ref{0, first.End(), 6}
		if spare != 0 {
			want = Ref{1, 0, 6}
		}
		if ref != want {
			t.Fatal(spare, ref)
		}
		if data, err := f.Read(ref); err != nil || string(data) != "second" {
			t.Fatal(spare, err)
		}
	}
}

func TestRemoveRotatesOnlyCurrent(t *testing.T) {
	f := openFamily(t, t.TempDir(), false)
	appendRecord(t, f, "old")
	f.Rotate()
	current := appendRecord(t, f, "current")
	if removed, err := f.RemoveExisting(0); err != nil || !removed {
		t.Fatal(removed, err)
	}
	if ref := appendRecord(t, f, "next"); ref != (Ref{1, current.End(), 4}) {
		t.Fatal("removing an older segment moved the append position", ref)
	}
	if removed, err := f.RemoveExisting(1); err != nil || !removed {
		t.Fatal(removed, err)
	}
	// The number of a removed segment is not reused while its owner is open.
	if ref := appendRecord(t, f, "last"); ref != (Ref{2, 0, 4}) {
		t.Fatal("removed segment reused", ref)
	}
}

// Rolling back to another position would delete published records.
func TestForeignCheckpoint(t *testing.T) {
	root := t.TempDir()
	f, other := openFamily(t, root, false), openFamily(t, root, true)
	foreign := other.Checkpoint()
	published := appendRecord(t, f, "published")
	f.Rotate()
	appendRecord(t, f, "later")
	late := f.Checkpoint()
	if err := f.Recover(map[uint64]uint64{0: published.End()}); err != nil {
		t.Fatal(err)
	}
	large := f.Checkpoint()
	large.size = f.limit + 1
	before := segments(t, root)
	for name, c := range map[string]Checkpoint{"empty": {}, "other family": foreign, "before recovery": late, "above limit": large} {
		if err := f.Rollback(c); !errors.Is(err, ErrCorrupt) {
			t.Fatal(name, err)
		}
		if !maps.Equal(before, segments(t, root)) {
			t.Fatal(name, "changed the directory")
		}
	}
}

func TestRecoveryKeepsOtherFiles(t *testing.T) {
	root := t.TempDir()
	f := openFamily(t, root, false)
	ref := appendRecord(t, f, "published")
	dir := filepath.Dir(f.path(0))
	// None of these is the canonical name of a block segment.
	names := []string{"blk1.dat", "blk0000001.dat", "blk+00001.dat", "blk000001.tmp", "rev000001.dat", "blk.dat", "notes.txt"}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Recover(map[uint64]uint64{0: ref.End()}); err != nil {
		t.Fatal(err)
	}
	files := segments(t, root)
	for _, name := range names {
		if files[filepath.Join(dir, name)] != name {
			t.Fatal("unrelated file changed", name)
		}
	}
	if len(files) != len(names)+1 {
		t.Fatal("unexpected files", len(files))
	}
}

func TestRecoveryReportsFailures(t *testing.T) {
	root := t.TempDir()
	f, undo := openFamily(t, root, false), openFamily(t, root, true)
	ref := appendRecord(t, f, "published")
	ends := map[uint64]uint64{0: ref.End()}
	// A directory that is not empty cannot be unlinked as a segment.
	blocked := f.path(5)
	if err := os.MkdirAll(filepath.Join(blocked, "x"), 0700); err != nil {
		t.Fatal(err)
	}
	orphan := appendRecord(t, undo, "orphan")
	if err := f.Recover(ends); err == nil || errors.Is(err, ErrCorrupt) {
		t.Fatal("failed removal hidden", err)
	}
	if err := RecoverBoth(f, undo, ends, nil); err == nil {
		t.Fatal("failed removal hidden")
	}
	if _, err := undo.Read(orphan); err != nil {
		t.Fatal("undo recovered after the blocks failed", err)
	}
	if err := os.RemoveAll(blocked); err != nil {
		t.Fatal(err)
	}
	if err := RecoverBoth(f, undo, ends, nil); err != nil {
		t.Fatal("recovery cannot be repeated", err)
	}
	if err := os.RemoveAll(filepath.Dir(f.path(0))); err != nil {
		t.Fatal(err)
	}
	if err := f.Recover(nil); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("missing directory accepted", err)
	}
}

// The owner keeps the checkpoint and tries again, so no failure can be hidden.
func TestRollbackReportsFailures(t *testing.T) {
	root := t.TempDir()
	f := openFamily(t, root, false)
	published := appendRecord(t, f, "published")
	c := f.Checkpoint()
	appendRecord(t, f, "tail")
	f.Rotate()
	last := f.last
	fault := errors.New("disk failure")
	noSync := func(string) error { return nil }
	if err := f.rollbackWith(c, func(*os.File) error { return fault }, noSync); !errors.Is(err, fault) || f.last != last {
		t.Fatal("failed file sync hidden", err)
	}
	// A directory that is not empty cannot be unlinked as a segment.
	blocked := f.path(last)
	if err := os.MkdirAll(filepath.Join(blocked, "x"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := f.Rollback(c); err == nil || f.last != last {
		t.Fatal("failed removal of a new segment hidden", err)
	}
	empty := Checkpoint{f, last, 0}
	if err := f.Rollback(empty); err == nil {
		t.Fatal("failed removal of an empty segment hidden")
	}
	if err := os.RemoveAll(blocked); err != nil {
		t.Fatal(err)
	}
	if err := f.Rollback(c); err != nil {
		t.Fatal("rollback cannot be repeated", err)
	}
	if ref := appendRecord(t, f, "next"); ref != (Ref{0, published.End(), 4}) {
		t.Fatal("wrong position after the rollback", ref)
	}
}
