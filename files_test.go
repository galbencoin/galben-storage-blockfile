package blockfile

import (
	"bytes"
	"errors"
	"os"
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
