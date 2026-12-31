// Segment messages identify the family and never its path.

package blockfile

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestSegmentLogging(t *testing.T) {
	root := t.TempDir()
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f, err := OpenWithLogger(root, false, 0, Available, logger)
	if err != nil {
		t.Fatal(err)
	}
	f.limit = HeaderSize + 8
	one := appendRecord(t, f, "retained")
	appendRecord(t, f, "orphan")
	if err := f.Recover(map[uint64]uint64{one.File: one.End()}); err != nil {
		t.Fatal(err)
	}
	got := logs.String()
	if strings.Count(got, `"[storage-blockfile] Segment created"`) != 2 || strings.Count(got, `"[storage-blockfile] Unpublished segment data removed"`) != 1 ||
		!strings.Contains(got, `"family":"blocks"`) || strings.Contains(got, root) {
		t.Fatal(got)
	}
}
