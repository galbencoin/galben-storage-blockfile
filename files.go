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
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"galben.org/node/internal/config"
	"galben.org/node/internal/storage/files"
)

// HeaderSize is the size of the local header that precedes each record:
// marker, version, data length and SHA-256 checksum.
const HeaderSize = 41

// Errors that callers classify with errors.Is.
var (
	ErrSpace   = errors.New("insufficient free disk space")
	ErrCorrupt = errors.New("invalid or truncated local record")
)

// Ref locates one record: segment number, header offset and data length.
type Ref struct{ File, Offset, Length uint64 }

// End saturates instead of wrapping, so an impossible reference always exceeds
// the segment limit and can never pass for a short published prefix.
func (r Ref) End() uint64 {
	const free = ^uint64(0) - HeaderSize
	if r.Length > free || r.Offset > free-r.Length {
		return ^uint64(0)
	}
	return r.Offset + HeaderSize + r.Length
}

// Files manages the segments of one family, blocks or undo data. The next
// record goes to segment last at offset size.
type Files struct {
	available                  func(string) (uint64, error)
	dir, prefix                string
	limit, reserve, last, size uint64
	logger                     *slog.Logger
}

// OpenWithSpace opens one family with a free space probe. It does not inspect
// existing segments. Unless the directory is known to be empty, the owner must
// call RecoverBoth before the first append. The segment directory entry is
// synced in root before returning. The owner is responsible for the durability
// of root itself.
func OpenWithSpace(root string, undo bool, minFree uint64, available func(string) (uint64, error)) (*Files, error) {
	return openWith(root, undo, minFree, available, files.SyncDir)
}

// OpenWithLogger is OpenWithSpace with an optional logger for the changes of
// the segments.
func OpenWithLogger(root string, undo bool, minFree uint64, available func(string) (uint64, error), logger *slog.Logger) (*Files, error) {
	f, err := OpenWithSpace(root, undo, minFree, available)
	if err != nil {
		return nil, err
	}
	f.logger = logger
	return f, nil
}

// openWith is OpenWithSpace with a replaceable directory sync. The functions
// ending in With receive their system calls so that tests can simulate
// failures.
func openWith(root string, undo bool, minFree uint64, available func(string) (uint64, error), syncDir func(string) error) (*Files, error) {
	dir, prefix, limit := "blocks", "blk", uint64(config.MaxBlockFileSize)
	// Undo data uses the same format with other names.
	if undo {
		dir, prefix, limit = "undo", "rev", config.MaxUndoFileSize
	}
	f := &Files{dir: filepath.Join(root, dir), prefix: prefix, limit: limit, reserve: minFree, available: available}
	if err := os.MkdirAll(f.dir, 0700); err != nil {
		return nil, err
	}
	// Sync even if the directory exists: an earlier attempt may have failed here.
	if err := syncDir(filepath.Dir(f.dir)); err != nil {
		return nil, err
	}
	return f, nil
}

// path returns the file name of segment n.
func (f *Files) path(n uint64) string {
	return filepath.Join(f.dir, fmt.Sprintf("%s%06d.dat", f.prefix, n))
}

// valid reports whether a complete record fits within the segment limit.
func (f *Files) valid(r Ref) bool { return r.Length != 0 && r.End() <= f.limit }

// readHeader checks the local header of r without reading the data. ErrCorrupt
// means that the header is damaged or describes another record.
func readHeader(file *os.File, r Ref) (h [HeaderSize]byte, err error) {
	if _, err = file.ReadAt(h[:], int64(r.Offset)); err != nil {
		return h, truncated(err)
	}
	if string(h[:4]) != "GLBN" || h[4] != 1 || uint64(binary.BigEndian.Uint32(h[5:])) != r.Length {
		return h, ErrCorrupt
	}
	return h, nil
}

// PublishedEnd returns the end to recover for a segment whose last published
// record is r. If the record header does not confirm r, it returns the file
// size instead, so that recovery keeps bytes that r may not describe. Recovery
// still rejects impossible references and missing or short segments.
func (f *Files) PublishedEnd(r Ref) (end uint64, result error) {
	end = r.End()
	if !f.valid(r) {
		return end, nil
	}
	file, err := os.Open(f.path(r.File))
	if errors.Is(err, os.ErrNotExist) {
		return end, nil
	}
	if err != nil {
		return 0, err
	}
	defer func() { result = errors.Join(result, file.Close()) }()
	if _, err = readHeader(file, r); !errors.Is(err, ErrCorrupt) {
		return end, err
	}
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	return max(end, uint64(info.Size())), nil
}

// recovery holds the validated changes of one segment family.
type recovery struct {
	files        *Files
	ends         map[uint64]uint64
	remove, trim []uint64
	last, size   uint64
}

// planRecovery validates every published end without modifying any file.
func (f *Files) planRecovery(ends map[uint64]uint64) (*recovery, error) {
	files, err := os.ReadDir(f.dir)
	if err != nil {
		return nil, err
	}
	p := &recovery{files: f, ends: ends}
	found := 0
	for _, file := range files {
		name := file.Name()
		// Ignore files that do not have the exact name of a segment.
		n, e := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(name, f.prefix), ".dat"), 10, 64)
		if e != nil || filepath.Base(f.path(n)) != name {
			continue
		}
		end, ok := ends[n]
		// No published record refers to this segment.
		if !ok {
			p.remove = append(p.remove, n)
			continue
		}
		found++
		info, e := file.Info()
		if e != nil {
			return nil, e
		}
		// A shorter file has lost published data, which cannot be recovered
		// here.
		if uint64(info.Size()) < end || end <= HeaderSize || end > f.limit {
			return nil, ErrCorrupt
		}
		if uint64(info.Size()) > end {
			p.trim = append(p.trim, n)
		}
		if n >= p.last {
			p.last = n
			p.size = end
		}
	}
	if found != len(ends) {
		return nil, ErrCorrupt
	}
	return p, nil
}

// apply removes the unreferenced segments, trims the tails and sets the
// append position.
func (p *recovery) apply() error {
	for _, n := range p.remove {
		if err := os.Remove(p.files.path(n)); err != nil {
			return err
		}
	}
	for _, n := range p.trim {
		if err := os.Truncate(p.files.path(n), int64(p.ends[n])); err != nil {
			return err
		}
	}
	p.files.last, p.files.size = p.last, p.size
	if len(p.remove) != 0 || len(p.trim) != 0 {
		p.files.log().Info("[storage-blockfile] Unpublished segment data removed", "family", p.files.family(), "removed", len(p.remove), "trimmed", len(p.trim))
	}
	p.files.log().Debug("[storage-blockfile] Segments ready", "family", p.files.family(), "segments", len(p.ends), "last", p.last, "size", p.size)
	return nil
}

// RecoverBoth trims only unpublished tails and removes unreferenced segments
// of the block and undo families of one store. Neither family is modified until
// both have been validated, so ErrCorrupt leaves all files untouched. It resets
// the append positions and invalidates earlier checkpoints. After any other
// error it must be repeated successfully before the next append.
func RecoverBoth(blocks, undo *Files, blockEnds, undoEnds map[uint64]uint64) error {
	b, err := blocks.planRecovery(blockEnds)
	if err != nil {
		return err
	}
	u, err := undo.planRecovery(undoEnds)
	if err != nil {
		return err
	}
	if err = b.apply(); err != nil {
		return err
	}
	return u.apply()
}

// Rotate makes the next record start a new segment. It does nothing if the
// current one is empty.
func (f *Files) Rotate() {
	if f.size != 0 {
		f.last++
		f.size = 0
	}
}

// Checkpoint identifies the end of an exclusively owned append sequence.
// The owner must not publish references or allow another writer before
// Rollback. Checkpoints are in-memory only; RecoverBoth handles process
// crashes.
type Checkpoint struct {
	owner      *Files
	last, size uint64
}

// Checkpoint returns the current append position.
func (f *Files) Checkpoint() Checkpoint {
	return Checkpoint{f, f.last, f.size}
}

// Rollback removes newly created files and trims only the unpublished tail
// of the original file. A failed rollback can be retried using the same
// checkpoint before any later writes or rotations.
func (f *Files) Rollback(c Checkpoint) error {
	return f.rollbackWith(c, (*os.File).Sync, files.SyncDir)
}

// rollbackWith is Rollback with replaceable syncs.
func (f *Files) rollbackWith(c Checkpoint, syncFile func(*os.File) error, syncDir func(string) error) error {
	if c.owner != f || c.last > f.last || c.size > f.limit {
		return ErrCorrupt
	}
	// Remove the segments created after the checkpoint.
	var result error
	for n := f.last; n > c.last; n-- {
		if err := os.Remove(f.path(n)); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, err)
		}
	}
	// The original segment did not exist yet when the checkpoint was taken.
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
		f.log().Debug("[storage-blockfile] Unpublished records rolled back", "family", f.family(), "segments", f.last-c.last, "last", c.last, "size", c.size)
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

// Append writes a record and returns its reference. The data is synced to
// disk before returning, but the reference is not published.
func (f *Files) Append(data []byte) (Ref, error) {
	return f.AppendMeasured(data, new(AppendStats))
}

// AppendMeasured adds timings to stats under the caller's append lock.
func (f *Files) AppendMeasured(data []byte, stats *AppendStats) (Ref, error) {
	return f.appendWith(data, stats, (*os.File).Sync, files.SyncDir)
}

// appendWith is AppendMeasured with replaceable syncs.
func (f *Files) appendWith(data []byte, stats *AppendStats, syncFile func(*os.File) error, syncDir func(string) error) (ref Ref, result error) {
	length := uint64(len(data))
	if length == 0 || length+HeaderSize > f.limit {
		return Ref{}, ErrCorrupt
	}
	// Keep the configured reserve free after this record.
	if f.reserve != 0 {
		free, e := f.available(f.dir)
		if e != nil {
			return Ref{}, e
		}
		if free < f.reserve || free-f.reserve < length+HeaderSize {
			return Ref{}, ErrSpace
		}
	}
	// A record never spans two segments.
	if f.size+HeaderSize+length > f.limit {
		f.Rotate()
	}
	r := Ref{f.last, f.size, length}
	file, err := os.OpenFile(f.path(r.File), os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return Ref{}, err
	}
	defer func() { result = errors.Join(result, file.Close()) }()
	// Header: marker, format version, data length and checksum.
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
	// The first record creates the file, so its directory entry must be
	// synced too.
	if r.Offset == 0 {
		start = time.Now()
		err = syncDir(f.dir)
		stats.DirSync += time.Since(start)
		stats.DirSyncs++
		if err != nil {
			return Ref{}, err
		}
		f.log().Debug("[storage-blockfile] Segment created", "family", f.family(), "segment", r.File)
	}
	// Advance only after every sync succeeds. A failed append is overwritten
	// later.
	f.size = r.End()
	return r, nil
}

// truncated classifies a short read as corruption and keeps the original error.
func truncated(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return errors.Join(ErrCorrupt, err)
	}
	return err
}

// Read returns ErrCorrupt for invalid references and for damaged or truncated
// records. Other I/O errors, including a missing segment, are returned as is.
func (f *Files) Read(r Ref) (raw []byte, result error) {
	if !f.valid(r) {
		return nil, ErrCorrupt
	}
	file, err := os.Open(f.path(r.File))
	if err != nil {
		return nil, err
	}
	defer func() { result = errors.Join(result, file.Close()) }()
	h, err := readHeader(file, r)
	if err != nil {
		return nil, err
	}
	data := make([]byte, r.Length)
	if _, err = io.ReadFull(io.NewSectionReader(file, int64(r.Offset)+HeaderSize, int64(r.Length)), data); err != nil {
		return nil, truncated(err)
	}
	sum := sha256.Sum256(data)
	if !bytes.Equal(sum[:], h[9:]) {
		return nil, ErrCorrupt
	}
	return data, nil
}

// RemoveExisting deletes a segment. It distinguishes a successful unlink from
// an already absent file, which is not an error. Repeat the call after an
// error: true with an error means that the file was unlinked but the directory
// sync failed.
func (f *Files) RemoveExisting(n uint64) (bool, error) {
	return f.removeWith(n, files.SyncDir)
}

// removeWith is RemoveExisting with a replaceable sync.
func (f *Files) removeWith(n uint64, syncDir func(string) error) (bool, error) {
	// Never append again to a segment number that has been removed.
	if n == f.last {
		f.Rotate()
	}
	err := os.Remove(f.path(n))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err == nil {
		f.log().Debug("[storage-blockfile] Segment removed", "family", f.family(), "segment", n)
	}
	// Sync even on a retry after a successful unlink but a failed dir sync.
	return err == nil, syncDir(f.dir)
}

// Slice is used by the transaction index; its caller checks the identifier.
// The record checksum is not verified. Errors are classified as in Read.
func (f *Files) Slice(r Ref, offset, length uint64) (raw []byte, result error) {
	if !f.valid(r) || length > r.Length || offset > r.Length-length {
		return nil, ErrCorrupt
	}
	file, err := os.Open(f.path(r.File))
	if err != nil {
		return nil, err
	}
	defer func() { result = errors.Join(result, file.Close()) }()
	out := make([]byte, length)
	if _, err = file.ReadAt(out, int64(r.Offset+HeaderSize+offset)); err != nil {
		return nil, truncated(err)
	}
	return out, nil
}
