package blockfile

import (
	"log/slog"
	"path/filepath"
)

// discard receives the messages of a family without a logger.
var discard = slog.New(slog.DiscardHandler)

// log returns the logger of the family. It is never nil.
func (f *Files) log() *slog.Logger {
	if f.logger == nil {
		return discard
	}
	return f.logger
}

// family returns the name that identifies the segments in the messages.
func (f *Files) family() string { return filepath.Base(f.dir) }
