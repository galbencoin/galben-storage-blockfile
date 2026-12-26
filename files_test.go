package blockfile

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSegmentRecovery(t *testing.T) {
	root := t.TempDir()
	f, err := Open(root, false, 0)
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
				f, err := Open(root, undo, 0)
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
					if err := SyncDir(dir); err != nil {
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
				f, err = Open(root, undo, 0)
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
				f, err := Open(t.TempDir(), undo, 0)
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
				if _, err := f.appendWith([]byte("partial!"), new(AppendStats), func(*os.File) error { return stop }, SyncDir); !errors.Is(err, stop) {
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
