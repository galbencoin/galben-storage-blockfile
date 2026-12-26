// Package blockfile stores versioned, checksummed records. Its owner serializes
// appends, publication and removal. Offsets point to the local record header.
package blockfile

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"galben.org/node/internal/config"
)

const HeaderSize = 41

var (
	ErrSpace   = errors.New("insufficient free disk space")
	ErrCorrupt = errors.New("invalid or truncated local record")
)

type Ref struct{ File, Offset, Length uint64 }

func (r Ref) End() uint64 { return r.Offset + HeaderSize + r.Length }

type Files struct {
	available                  func(string) (uint64, error)
	dir, prefix                string
	limit, reserve, last, size uint64
}

func Open(root string, undo bool, minFree uint64) (*Files, error) {
	return OpenWithSpace(root, undo, minFree, Available)
}

func OpenWithSpace(root string, undo bool, minFree uint64, available func(string) (uint64, error)) (*Files, error) {
	dir, prefix, limit := "blocks", "blk", uint64(config.MaxBlockFileSize)
	if undo {
		dir, prefix, limit = "undo", "rev", config.MaxUndoFileSize
	}
	f := &Files{dir: filepath.Join(root, dir), prefix: prefix, limit: limit, reserve: minFree, available: available}
	if err := os.MkdirAll(f.dir, 0700); err != nil {
		return nil, err
	}
	return f, nil
}

func (f *Files) path(n uint64) string {
	return filepath.Join(f.dir, fmt.Sprintf("%s%06d.dat", f.prefix, n))
}

func SyncDir(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// Recover trims only unpublished tails and removes unreferenced segments.
func (f *Files) Recover(ends map[uint64]uint64) error {
	files, err := os.ReadDir(f.dir)
	if err != nil {
		return err
	}
	found := 0
	for _, file := range files {
		name := file.Name()
		n, e := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(name, f.prefix), ".dat"), 10, 64)
		if e != nil || filepath.Base(f.path(n)) != name {
			continue
		}
		end, ok := ends[n]
		if !ok {
			if err := os.Remove(f.path(n)); err != nil {
				return err
			}
			continue
		}
		found++
		info, e := file.Info()
		if e != nil {
			return e
		}
		if uint64(info.Size()) < end || end > f.limit {
			return ErrCorrupt
		}
		if uint64(info.Size()) > end {
			if e = os.Truncate(f.path(n), int64(end)); e != nil {
				return e
			}
		}
		if n >= f.last {
			f.last = n
			f.size = end
		}
	}
	if found != len(ends) {
		return ErrCorrupt
	}
	return nil
}

func (f *Files) Rotate() {
	if f.size != 0 {
		f.last++
		f.size = 0
	}
}

// Checkpoint identifies the end of an exclusively owned append sequence.
// The owner must not publish references or allow another writer before
// Rollback. Checkpoints are in-memory only; Recover handles process crashes.
type Checkpoint struct {
	owner      *Files
	last, size uint64
}

func (f *Files) Checkpoint() Checkpoint {
	return Checkpoint{f, f.last, f.size}
}

// Rollback removes newly created files and trims only the unpublished tail
// of the original file. A failed rollback can be retried using the same
// checkpoint before any later writes or rotations.
func (f *Files) Rollback(c Checkpoint) error {
	return f.rollbackWith(c, (*os.File).Sync, SyncDir)
}

func (f *Files) rollbackWith(c Checkpoint, syncFile func(*os.File) error, syncDir func(string) error) error {
	if c.owner != f || c.last > f.last || c.size > f.limit {
		return ErrCorrupt
	}
	var result error
	for n := f.last; n > c.last; n-- {
		if err := os.Remove(f.path(n)); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, err)
		}
	}
	if c.size == 0 {
		if err := os.Remove(f.path(c.last)); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, err)
		}
	} else {
		file, err := os.OpenFile(f.path(c.last), os.O_WRONLY, 0600)
		if err == nil {
			info, e := file.Stat()
			if e == nil {
				if uint64(info.Size()) < c.size {
					e = ErrCorrupt
				} else if uint64(info.Size()) > c.size {
					e = file.Truncate(int64(c.size))
				}
			}
			if e == nil {
				e = syncFile(file)
			}
			err = errors.Join(e, file.Close())
		}
		result = errors.Join(result, err)
	}
	// Sync even on a retry after a successful unlink but a failed dir sync.
	result = errors.Join(result, syncDir(f.dir))
	if result == nil {
		f.last, f.size = c.last, c.size
	}
	return result
}

// AppendStats counts logical requests, including failed attempts. Directory
// syncs are separate from file syncs and may be no-ops on some platforms.
type AppendStats struct {
	Writes, Syncs, DirSyncs uint64
	Write, Sync, DirSync    time.Duration
}

func (f *Files) Append(data []byte) (Ref, error) {
	return f.AppendMeasured(data, new(AppendStats))
}

// AppendMeasured adds timings to stats under the caller's append lock.
func (f *Files) AppendMeasured(data []byte, stats *AppendStats) (Ref, error) {
	return f.appendWith(data, stats, (*os.File).Sync, SyncDir)
}

func (f *Files) appendWith(data []byte, stats *AppendStats, syncFile func(*os.File) error, syncDir func(string) error) (ref Ref, result error) {
	length := uint64(len(data))
	if length == 0 || length+HeaderSize > f.limit {
		return Ref{}, ErrCorrupt
	}
	if f.reserve != 0 {
		free, e := f.available(f.dir)
		if e != nil {
			return Ref{}, e
		}
		if free < f.reserve || free-f.reserve < length+HeaderSize {
			return Ref{}, ErrSpace
		}
	}
	if f.size+HeaderSize+length > f.limit {
		f.Rotate()
	}
	r := Ref{f.last, f.size, length}
	file, err := os.OpenFile(f.path(r.File), os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return Ref{}, err
	}
	defer func() { result = errors.Join(result, file.Close()) }()
	var h [HeaderSize]byte
	copy(h[:], "GLBN")
	h[4] = 1
	binary.BigEndian.PutUint32(h[5:], uint32(length))
	sum := sha256.Sum256(data)
	copy(h[9:], sum[:])
	start := time.Now()
	_, err = file.WriteAt(h[:], int64(r.Offset))
	if err == nil {
		_, err = file.WriteAt(data, int64(r.Offset)+HeaderSize)
	}
	stats.Write += time.Since(start)
	stats.Writes++
	if err != nil {
		return Ref{}, err
	}
	start = time.Now()
	err = syncFile(file)
	stats.Sync += time.Since(start)
	stats.Syncs++
	if err != nil {
		return Ref{}, err
	}
	if r.Offset == 0 {
		start = time.Now()
		err = syncDir(f.dir)
		stats.DirSync += time.Since(start)
		stats.DirSyncs++
		if err != nil {
			return Ref{}, err
		}
	}
	f.size = r.End()
	return r, nil
}

func (f *Files) Read(r Ref) (raw []byte, result error) {
	if r.Length == 0 || r.Length > f.limit || r.Offset > f.limit || r.End() > f.limit {
		return nil, ErrCorrupt
	}
	file, err := os.Open(f.path(r.File))
	if err != nil {
		return nil, err
	}
	defer func() { result = errors.Join(result, file.Close()) }()
	var h [HeaderSize]byte
	if _, err = file.ReadAt(h[:], int64(r.Offset)); err != nil {
		return nil, err
	}
	if string(h[:4]) != "GLBN" || h[4] != 1 || uint64(binary.BigEndian.Uint32(h[5:])) != r.Length {
		return nil, ErrCorrupt
	}
	data := make([]byte, r.Length)
	if _, err = io.ReadFull(io.NewSectionReader(file, int64(r.Offset)+HeaderSize, int64(r.Length)), data); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if !bytes.Equal(sum[:], h[9:]) {
		return nil, ErrCorrupt
	}
	return data, nil
}

func (f *Files) Remove(n uint64) error {
	_, err := f.RemoveExisting(n)
	return err
}

// RemoveExisting distinguishes a successful unlink from an already absent file.
func (f *Files) RemoveExisting(n uint64) (bool, error) {
	if n == f.last {
		f.Rotate()
	}
	err := os.Remove(f.path(n))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, SyncDir(f.dir)
}

// Slice is used by the transaction index; its caller checks the identifier.
func (f *Files) Slice(r Ref, offset, length uint64) (raw []byte, result error) {
	if length > r.Length || offset > r.Length-length || r.End() > f.limit {
		return nil, ErrCorrupt
	}
	file, err := os.Open(f.path(r.File))
	if err != nil {
		return nil, err
	}
	defer func() { result = errors.Join(result, file.Close()) }()
	out := make([]byte, length)
	_, err = file.ReadAt(out, int64(r.Offset+HeaderSize+offset))
	return out, err
}
