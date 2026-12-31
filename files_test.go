// Appending, recovery and rollback of segments, with simulated failures.

package blockfile

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"galben.org/node/internal/storage/files"
)

// Recover runs the recovery of a single family.
func (f *Files) Recover(ends map[uint64]uint64) error {
	p, err := f.planRecovery(ends)
	if err != nil {
		return err
	}
	return p.apply()
}

func TestSegmentRecovery(t *testing.T) {
	root := t.TempDir()
	f, err := OpenWithSpace(root, false, 0, Available)
	if err != nil {
		t.Fatal(err)
	}
	f.limit = HeaderSize + 8
	one, err := f.Append([]byte("retained"))
	if err != nil {
		t.Fatal(err)
	}
	two, err := f.Append([]byte("orphan"))
	if err != nil || one.File == two.File {
		t.Fatal(err)
	}
	if err = f.Recover(map[uint64]uint64{one.File: one.End()}); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(f.path(two.File)); !os.IsNotExist(err) {
		t.Fatal("orphan survived")
	}
	data, err := f.Read(one)
	if err != nil || !bytes.Equal(data, []byte("retained")) {
		t.Fatal(err)
	}
	file, err := os.OpenFile(f.path(one.File), os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.WriteAt([]byte("x"), HeaderSize); err != nil {
		t.Fatal(err)
	}
	file.Close()
	if _, err = f.Read(one); !errors.Is(err, ErrCorrupt) {
		t.Fatal(err)
	}
	if err = os.Truncate(f.path(one.File), int64(one.End()-1)); err != nil {
		t.Fatal(err)
	}
	if err = f.Recover(map[uint64]uint64{one.File: one.End()}); !errors.Is(err, ErrCorrupt) {
		t.Fatal(err)
	}
}

func TestAppendSpaceBoundary(t *testing.T) {
	data := []byte("frame")
	const reserve = 1024
	free := uint64(reserve + HeaderSize + len(data) - 1)
	f, err := OpenWithSpace(t.TempDir(), false, reserve, func(string) (uint64, error) { return free, nil })
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Append(data); !errors.Is(err, ErrSpace) || f.size != 0 {
		t.Fatal("reserve violated", err)
	}
	free++
	ref, err := f.Append(data)
	if err != nil || ref.Offset != 0 || ref.End() != free-reserve {
		t.Fatal("exact fit rejected", ref, err)
	}
}

func TestAppendSyncBoundaries(t *testing.T) {
	for _, undo := range []bool{false, true} {
		for _, cut := range []string{"before-file", "after-file", "before-directory", "after-directory"} {
			name := "body/"
			if undo {
				name = "undo/"
			}
			t.Run(name+cut, func(t *testing.T) {
				root := t.TempDir()
				f, err := OpenWithSpace(root, undo, 0, Available)
				if err != nil {
					t.Fatal(err)
				}
				first, err := f.Append([]byte("published"))
				if err != nil {
					t.Fatal(err)
				}
				f.Rotate()
				stop := errors.New("interrupted append")
				var stats AppendStats
				ref, err := f.appendWith([]byte("tail"), &stats, func(file *os.File) error {
					if cut == "before-file" {
						return stop
					}
					if err := file.Sync(); err != nil {
						return err
					}
					if cut == "after-file" {
						return stop
					}
					return nil
				}, func(dir string) error {
					if cut == "before-directory" {
						return stop
					}
					if err := files.SyncDir(dir); err != nil {
						return err
					}
					return stop
				})
				if !errors.Is(err, stop) || ref != (Ref{}) || f.size != 0 || stats.Writes != 1 || stats.Syncs != 1 {
					t.Fatal("published incomplete append", ref, stats, err)
				}
				if (stats.DirSyncs == 1) != (cut == "before-directory" || cut == "after-directory") {
					t.Fatal("unexpected directory sync", stats)
				}
				tail := f.path(f.last)
				f, err = OpenWithSpace(root, undo, 0, Available)
				if err != nil {
					t.Fatal(err)
				}
				if err = f.Recover(map[uint64]uint64{first.File: first.End()}); err != nil {
					t.Fatal(err)
				}
				if _, err = os.Stat(tail); !os.IsNotExist(err) {
					t.Fatal("unpublished segment retained", err)
				}
				if raw, err := f.Read(first); err != nil || string(raw) != "published" {
					t.Fatal("published prefix lost", err)
				}
			})
		}
	}
}

func TestAppendRollback(t *testing.T) {
	for _, undo := range []bool{false, true} {
		for _, rotate := range []bool{false, true} {
			name := "body"
			if undo {
				name = "undo"
			}
			if rotate {
				name += "/rotated"
			}
			t.Run(name, func(t *testing.T) {
				f, err := OpenWithSpace(t.TempDir(), undo, 0, Available)
				if err != nil {
					t.Fatal(err)
				}
				f.limit = 2 * (HeaderSize + 8)
				first, err := f.Append([]byte("retained"))
				if err != nil {
					t.Fatal(err)
				}
				if rotate {
					f.Rotate()
				}
				c := f.Checkpoint()
				for range 3 {
					if _, err := f.Append([]byte("orphaned")); err != nil {
						t.Fatal(err)
					}
				}
				stop := errors.New("injected file sync failure")
				if _, err := f.appendWith([]byte("partial!"), new(AppendStats), func(*os.File) error { return stop }, files.SyncDir); !errors.Is(err, stop) {
					t.Fatal("missing append failure", err)
				}
				last, size := f.last, f.size
				cleanup := errors.New("injected directory sync failure")
				if err := f.rollbackWith(c, (*os.File).Sync, func(string) error { return cleanup }); !errors.Is(err, cleanup) || f.last != last || f.size != size {
					t.Fatal("failed rollback acknowledged", err)
				}
				if err := f.Rollback(c); err != nil {
					t.Fatal("rollback retry", err)
				}
				entries, err := os.ReadDir(f.dir)
				if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(f.path(first.File)) {
					t.Fatal("unpublished segments survived", err)
				}
				if info, err := entries[0].Info(); err != nil || uint64(info.Size()) != first.End() {
					t.Fatal("published file length changed", err)
				}
				if raw, err := f.Read(first); err != nil || string(raw) != "retained" {
					t.Fatal("published data lost", err)
				}
				ref, err := f.Append([]byte("retry!!!"))
				if err != nil || ref.File != c.last || ref.Offset != c.size {
					t.Fatal("append did not reuse recovered tail", ref, err)
				}
				if raw, err := f.Read(ref); err != nil || string(raw) != "retry!!!" {
					t.Fatal("recovered append failed", err)
				}
			})
		}
	}
}

func openFamily(t *testing.T, root string, undo bool) *Files {
	t.Helper()
	f, err := OpenWithSpace(root, undo, 0, Available)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func appendRecord(t *testing.T, f *Files, data string) Ref {
	t.Helper()
	ref, err := f.Append([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

// segments maps every file below root to its content.
func segments(t *testing.T, root string) map[string]string {
	t.Helper()
	files := make(map[string]string)
	if err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		files[path] = string(data)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return files
}

func TestReferenceBounds(t *testing.T) {
	const top = ^uint64(0)
	for _, undo := range []bool{false, true} {
		root := t.TempDir()
		f := openFamily(t, root, undo)
		ref := appendRecord(t, f, "payload")
		f.limit = ref.End()
		if f.valid(Ref{0, 1, ref.Length}) || f.valid(Ref{0, 0, ref.Length + 1}) || !f.valid(ref) {
			t.Fatal("segment limit is not exact")
		}
		before := segments(t, root)
		for _, bad := range []Ref{
			{0, top - HeaderSize + 1, 7},
			{0, top, 1},
			{0, 0, top},
			{0, top, top},
			{0, top - HeaderSize, 1},
			{0, 1, top - HeaderSize},
		} {
			if bad.End() <= f.limit {
				t.Fatal("reference end wrapped", bad, bad.End())
			}
			if data, err := f.Read(bad); data != nil || !errors.Is(err, ErrCorrupt) {
				t.Fatal("invalid reference read", bad, err)
			}
			if data, err := f.Slice(bad, 0, 1); data != nil || !errors.Is(err, ErrCorrupt) {
				t.Fatal("invalid reference sliced", bad, err)
			}
			// A valid reference to the same segment must not mask the bad one.
			for _, end := range []uint64{bad.End(), max(ref.End(), bad.End())} {
				if err := openFamily(t, root, undo).Recover(map[uint64]uint64{0: end}); !errors.Is(err, ErrCorrupt) {
					t.Fatal("invalid end recovered", bad, err)
				}
			}
		}
		if _, err := f.Read(Ref{}); !errors.Is(err, ErrCorrupt) {
			t.Fatal("empty reference read", err)
		}
		if (Ref{0, top - HeaderSize - 2, 1}).End() != top-1 {
			t.Fatal("largest representable end changed")
		}
		if !maps.Equal(before, segments(t, root)) {
			t.Fatal("rejected references changed the segment")
		}
	}
}

func TestRecoveryValidatesBeforeChanges(t *testing.T) {
	for _, undo := range []bool{false, true} {
		root := t.TempDir()
		f := openFamily(t, root, undo)
		var refs []Ref
		for range 4 {
			refs = append(refs, appendRecord(t, f, "published"))
			appendRecord(t, f, "tail")
			f.Rotate()
		}
		before := segments(t, root)
		end := refs[0].End()
		for name, ends := range map[string]map[uint64]uint64{
			"missing segment": {0: end, 9: end},
			"short segment":   {0: end, 3: 1000},
			"empty end":       {0: end, 3: 0},
			"header only":     {0: end, 3: HeaderSize},
			"above limit":     {0: end, 3: f.limit + 1},
		} {
			if err := openFamily(t, root, undo).Recover(ends); !errors.Is(err, ErrCorrupt) {
				t.Fatal(name, err)
			}
			if !maps.Equal(before, segments(t, root)) {
				t.Fatal(name, "changed the directory")
			}
		}
		// The correct references still work after the rejected ones.
		f = openFamily(t, root, undo)
		if err := f.Recover(map[uint64]uint64{1: end, 3: end}); err != nil {
			t.Fatal(err)
		}
		if files := segments(t, root); len(files) != 2 || uint64(len(files[f.path(1)])) != end || uint64(len(files[f.path(3)])) != end {
			t.Fatal("unexpected recovered segments", len(files))
		}
	}
}

func TestRecoverBoth(t *testing.T) {
	root := t.TempDir()
	open := func() (*Files, *Files) { return openFamily(t, root, false), openFamily(t, root, true) }
	blocks, undo := open()
	body, rev := appendRecord(t, blocks, "body"), appendRecord(t, undo, "undo")
	for _, f := range []*Files{blocks, undo} {
		appendRecord(t, f, "tail")
		f.Rotate()
		appendRecord(t, f, "orphan")
	}
	before := segments(t, root)
	valid := [2]map[uint64]uint64{{0: body.End()}, {0: rev.End()}}
	for _, bad := range []map[uint64]uint64{{0: 1000}, {0: rev.End(), 7: rev.End()}, {0: ^uint64(0)}} {
		for family := range valid {
			ends := valid
			ends[family] = bad
			blocks, undo = open()
			if err := RecoverBoth(blocks, undo, ends[0], ends[1]); !errors.Is(err, ErrCorrupt) {
				t.Fatal("invalid family accepted", family, bad, err)
			}
			if !maps.Equal(before, segments(t, root)) {
				t.Fatal("one family changed before both were validated", family, bad)
			}
		}
	}
	if err := RecoverBoth(blocks, undo, valid[0], valid[1]); err != nil {
		t.Fatal(err)
	}
	files := segments(t, root)
	if len(files) != 2 || uint64(len(files[blocks.path(0)])) != body.End() || uint64(len(files[undo.path(0)])) != rev.End() {
		t.Fatal("unpublished data survived", len(files))
	}
	for _, f := range []*Files{blocks, undo} {
		if ref := appendRecord(t, f, "next"); ref.File != 0 || ref.Offset != body.End() {
			t.Fatal("append does not follow the published prefix", ref)
		}
	}
}

func TestRecoverResetsPosition(t *testing.T) {
	for _, undo := range []bool{false, true} {
		root := t.TempDir()
		f := openFamily(t, root, undo)
		first := appendRecord(t, f, "A")
		f.Rotate()
		appendRecord(t, f, "B")
		ends := map[uint64]uint64{0: first.End()}
		for range 2 {
			if err := f.Recover(ends); err != nil {
				t.Fatal(err)
			}
			reopened := openFamily(t, root, undo)
			if err := reopened.Recover(ends); err != nil {
				t.Fatal(err)
			}
			if f.last != reopened.last || f.size != reopened.size {
				t.Fatal("reused position differs from a new instance", f.last, f.size)
			}
		}
		if ref := appendRecord(t, f, "C"); ref != (Ref{0, first.End(), 1}) {
			t.Fatal("stale position", ref)
		}
		if err := f.Recover(nil); err != nil {
			t.Fatal(err)
		}
		if files := segments(t, root); len(files) != 0 {
			t.Fatal("unreferenced segments survived", len(files))
		}
		var stats AppendStats
		if ref, err := f.AppendMeasured([]byte("D"), &stats); err != nil || ref != (Ref{0, 0, 1}) || stats.DirSyncs != 1 {
			t.Fatal("empty store does not start at zero", ref, stats, err)
		}
	}
}

func TestRecoverySelectsHighestSegment(t *testing.T) {
	root := t.TempDir()
	f := openFamily(t, root, false)
	ends := make(map[uint64]uint64)
	// The wider name sorts first in the directory listing.
	for i, n := range []uint64{999999, 1000000} {
		f.last, f.size = n, 0
		ends[n] = appendRecord(t, f, "segment"[:i+1]).End()
	}
	f = openFamily(t, root, false)
	if err := f.Recover(ends); err != nil || f.last != 1000000 || f.size != ends[1000000] {
		t.Fatal("wrong append position", f.last, f.size, err)
	}
}

func TestOpenSyncsParent(t *testing.T) {
	root := t.TempDir()
	for _, undo := range []bool{false, true} {
		stop := errors.New("injected parent sync failure")
		var synced []string
		fail := true
		syncDir := func(path string) error {
			synced = append(synced, path)
			if fail {
				return stop
			}
			return files.SyncDir(path)
		}
		// The directory is already visible when the open is retried.
		for range 2 {
			if f, err := openWith(root, undo, 0, Available, syncDir); f != nil || !errors.Is(err, stop) {
				t.Fatal("unsynced directory accepted", err)
			}
		}
		fail = false
		f, err := openWith(root, undo, 0, Available, syncDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(synced) != 3 || synced[0] != root || synced[1] != root || synced[2] != root || filepath.Dir(f.dir) != root {
			t.Fatal("unexpected parent syncs", synced)
		}
	}
}

func TestRemoveRetriesSync(t *testing.T) {
	for _, undo := range []bool{false, true} {
		f := openFamily(t, t.TempDir(), undo)
		old := appendRecord(t, f, "old")
		f.Rotate()
		kept := appendRecord(t, f, "kept")
		f.Rotate()
		current := appendRecord(t, f, "current")
		stop := errors.New("injected directory sync failure")
		failSync := func(string) error { return stop }
		for _, n := range []uint64{old.File, current.File} {
			if removed, err := f.removeWith(n, failSync); !removed || !errors.Is(err, stop) {
				t.Fatal("first removal", removed, err)
			}
			if removed, err := f.removeWith(n, failSync); removed || !errors.Is(err, stop) {
				t.Fatal("pending sync acknowledged", removed, err)
			}
			if removed, err := f.RemoveExisting(n); removed || err != nil {
				t.Fatal("removal retry", removed, err)
			}
		}
		if raw, err := f.Read(kept); err != nil || string(raw) != "kept" {
			t.Fatal("unrelated segment lost", err)
		}
		if _, err := f.Read(old); !errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrCorrupt) {
			t.Fatal("missing segment misclassified", err)
		}
		if ref := appendRecord(t, f, "next"); ref.File != current.File+1 || ref.Offset != 0 {
			t.Fatal("removed segment reused", ref)
		}
		if _, err := f.RemoveExisting(kept.File); err != nil {
			t.Fatal(err)
		}
		// A real unlink failure must not be reported as a removal.
		if err := os.MkdirAll(filepath.Join(f.path(50), "child"), 0700); err != nil {
			t.Fatal(err)
		}
		if removed, err := f.RemoveExisting(50); removed || err == nil {
			t.Fatal("failed unlink acknowledged", removed, err)
		}
	}
}

func TestTruncatedRecords(t *testing.T) {
	for _, undo := range []bool{false, true} {
		f := openFamily(t, t.TempDir(), undo)
		ref := appendRecord(t, f, "payload")
		for size := int64(ref.End()) - 1; size >= 0; size-- {
			if err := os.Truncate(f.path(ref.File), size); err != nil {
				t.Fatal(err)
			}
			if data, err := f.Read(ref); data != nil || !errors.Is(err, ErrCorrupt) || !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatal("truncated read", size, err)
			}
			if data, err := f.Slice(ref, 0, ref.Length); data != nil || !errors.Is(err, ErrCorrupt) || !errors.Is(err, io.EOF) {
				t.Fatal("truncated slice", size, err)
			}
		}
		ref.File++
		if _, err := f.Read(ref); !errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrCorrupt) {
			t.Fatal("missing segment misclassified", err)
		}
		if _, err := f.Slice(ref, 0, 1); !errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrCorrupt) {
			t.Fatal("missing segment misclassified", err)
		}
	}
}

func TestSliceRanges(t *testing.T) {
	f := openFamily(t, t.TempDir(), false)
	appendRecord(t, f, "before")
	ref := appendRecord(t, f, "payload")
	appendRecord(t, f, "after")
	for _, c := range []struct {
		offset, length uint64
		want           string
	}{{0, 7, "payload"}, {0, 1, "p"}, {6, 1, "d"}, {2, 3, "ylo"}, {0, 0, ""}, {7, 0, ""}} {
		if raw, err := f.Slice(ref, c.offset, c.length); err != nil || string(raw) != c.want {
			t.Fatalf("slice %d+%d: %q %v", c.offset, c.length, raw, err)
		}
	}
	for _, c := range [][2]uint64{{0, 8}, {1, 7}, {7, 1}, {8, 0}, {^uint64(0), 1}, {1, ^uint64(0)}} {
		if raw, err := f.Slice(ref, c[0], c[1]); raw != nil || !errors.Is(err, ErrCorrupt) {
			t.Fatal("range outside the record", c, err)
		}
	}
}

func TestAppendSizeLimit(t *testing.T) {
	f := openFamily(t, t.TempDir(), false)
	f.limit = HeaderSize + 8
	if _, err := f.Append(make([]byte, 9)); !errors.Is(err, ErrCorrupt) {
		t.Fatal("oversized record accepted", err)
	}
	if ref := appendRecord(t, f, "8 bytes!"); ref.End() != f.limit {
		t.Fatal("exact fit rejected", ref)
	}
}

func TestAppendSpaceProbe(t *testing.T) {
	stop := errors.New("injected probe failure")
	for _, want := range []error{ErrSpace, stop} {
		root := t.TempDir()
		f, err := OpenWithSpace(root, false, 1, func(string) (uint64, error) {
			if want == stop {
				return 0, stop
			}
			return 0, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.Append([]byte("frame")); !errors.Is(err, want) || len(segments(t, root)) != 0 {
			t.Fatal("append without free space", err)
		}
	}
}

func TestPublishedEnd(t *testing.T) {
	for _, undo := range []bool{false, true} {
		root := t.TempDir()
		f := openFamily(t, root, undo)
		first := appendRecord(t, f, "first")
		last := appendRecord(t, f, "last record")
		appendRecord(t, f, "unpublished")
		size := f.size
		for name, c := range map[string]struct {
			ref Ref
			end uint64
		}{
			"confirmed":    {last, last.End()},
			"earlier":      {first, first.End()},
			"short length": {Ref{0, last.Offset, last.Length - 1}, size},
			"long length":  {Ref{0, last.Offset, last.Length + 1}, size},
			"wrong offset": {Ref{0, last.Offset - 1, last.Length}, size},
			"past the end": {Ref{0, size, 1}, size + HeaderSize + 1},
			"no segment":   {Ref{7, 0, 1}, HeaderSize + 1},
			"impossible":   {Ref{0, ^uint64(0), 1}, ^uint64(0)},
		} {
			if end, err := f.PublishedEnd(c.ref); err != nil || end != c.end {
				t.Fatal(name, end, err)
			}
		}
		before := segments(t, root)
		// A damaged header must not turn published bytes into a removable tail.
		path := f.path(0)
		content := []byte(before[path])
		for _, offset := range []uint64{0, 4, 5, 8} {
			changed := bytes.Clone(content)
			changed[last.Offset+offset] ^= 1
			if err := os.WriteFile(path, changed, 0600); err != nil {
				t.Fatal(err)
			}
			end, err := f.PublishedEnd(last)
			if err != nil || end != size {
				t.Fatal("damaged header confirmed the reference", offset, end, err)
			}
			if err = f.Recover(map[uint64]uint64{0: end}); err != nil || segments(t, root)[path] != string(changed) {
				t.Fatal("recovery changed an unconfirmed segment", err)
			}
		}
		if err := os.WriteFile(path, content, 0600); err != nil {
			t.Fatal(err)
		}
		end, err := f.PublishedEnd(last)
		if err != nil {
			t.Fatal(err)
		}
		if err = f.Recover(map[uint64]uint64{0: end}); err != nil || segments(t, root)[path] != before[path][:last.End()] {
			t.Fatal("unpublished tail survived", err)
		}
	}
}
