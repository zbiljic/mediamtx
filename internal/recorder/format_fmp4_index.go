package recorder

import (
	"fmt"
	"io"
	"os"
	"time"

	"github.com/bluenviron/mediamtx/internal/logger"
)

// countingWriter counts the bytes written through it.
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// formatFMP4Index appends one line per part to the index file of a segment.
// The index is advisory: on error it is removed and the segment is not affected.
type formatFMP4Index struct {
	ri   *recorderInstance
	path string

	f *os.File // nil when the index is not available
}

func (x *formatFMP4Index) initialize(initSize int64) {
	f, err := os.Create(x.path)
	if err != nil {
		x.ri.Log(logger.Warn, "unable to create segment index %s: %v", x.path, err)
		return
	}
	x.f = f

	x.write(fmt.Appendf(nil, `{"version":1,"format":"fmp4","init":{"offset":0,"size":%d}}`+"\n", initSize))
}

func (x *formatFMP4Index) writePart(offset int64, size int64, start time.Duration, sync bool) {
	x.write(fmt.Appendf(nil, "[%d,%d,%d,%t]\n", offset, size, int64(start), sync))
}

// close writes the footer, if the segment was closed successfully, and closes the file.
func (x *formatFMP4Index) close(complete bool, size int64, duration time.Duration) {
	if complete {
		x.write(fmt.Appendf(nil, `{"size":%d,"duration":%d}`+"\n", size, int64(duration)))
	}

	if x.f == nil {
		return
	}

	err := x.f.Close()
	x.f = nil
	if err != nil {
		x.ri.Log(logger.Warn, "unable to close segment index %s: %v", x.path, err)
	}
}

func (x *formatFMP4Index) write(buf []byte) {
	if x.f == nil {
		return
	}

	_, err := x.f.Write(buf)
	if err != nil {
		x.ri.Log(logger.Warn, "unable to write segment index %s: %v", x.path, err)
		x.f.Close()
		x.f = nil
		os.Remove(x.path)
	}
}
