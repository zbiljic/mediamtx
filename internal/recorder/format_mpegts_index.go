package recorder

import (
	"time"

	"github.com/bluenviron/mediamtx/internal/recordstore"
)

// formatMPEGTSIndex keeps track of the parts of a MPEG-TS segment
// and writes a line of the segment index when a part ends.
// A part is made of the bytes written between two flushes of the buffer.
// All methods can be called on a nil pointer, which stands for a disabled index.
type formatMPEGTSIndex struct {
	f        *formatMPEGTS
	startDTS time.Duration
	base     int64 // bytes written before the segment
	writer   *segmentIndexWriter
	size     int64 // end of the last part written to the index

	// current part, valid when open is true
	open         bool
	offset       int64
	firstDTS     time.Duration
	hasVideo     bool
	videoDTS     time.Duration
	videoRandomA bool
}

func (f *formatMPEGTS) newSegmentIndex(startDTS time.Duration) *formatMPEGTSIndex {
	if !f.ri.segmentIndex {
		return nil
	}

	// the previous segment has been flushed, therefore all bytes counted so far belong to it
	return &formatMPEGTSIndex{
		f:        f,
		startDTS: startDTS,
		base:     f.cw.n,
	}
}

// create creates the index file, once the segment file has been created.
func (x *formatMPEGTSIndex) create(segmentPath string) {
	if x == nil {
		return
	}

	x.writer = &segmentIndexWriter{
		ri:   x.f.ri,
		path: recordstore.SegmentIndexPath(segmentPath),
	}
	x.writer.initializeMPEGTS()
}

// needsCut returns whether a unit must start a new part instead of joining the current one:
// a video keyframe arrives in a part whose video starts in the middle of a GOP.
func (x *formatMPEGTSIndex) needsCut(isVideo bool, randomAccess bool) bool {
	return x != nil && isVideo && randomAccess && x.hasVideo && !x.videoRandomA
}

// beginUnit must be called before a unit is written.
func (x *formatMPEGTSIndex) beginUnit(dts time.Duration, isVideo bool, randomAccess bool) error {
	if x == nil {
		return nil
	}

	if !x.open {
		x.open = true
		x.offset = x.f.cw.n - x.base
		x.firstDTS = dts

		// the muxer writes the tables by itself before its first unit.
		// Later, we write them at the beginning of each part, in order to make it self-contained.
		if x.f.cw.n != 0 {
			_, err := x.f.mw.WriteTables()
			if err != nil {
				return err
			}
		}
	}

	if isVideo && !x.hasVideo {
		x.hasVideo = true
		x.videoDTS = dts
		x.videoRandomA = randomAccess
	}

	return nil
}

// endPart writes the line of the current part, if any.
// It must be called after the buffer has been successfully flushed.
func (x *formatMPEGTSIndex) endPart() {
	if x == nil || !x.open {
		return
	}

	start := x.firstDTS
	if x.hasVideo {
		start = x.videoDTS
	}

	// a decoder can start at a part only if it begins with a video keyframe
	sync := !x.f.hasVideo
	if x.hasVideo {
		sync = x.videoRandomA
	}

	end := x.f.cw.n - x.base
	if x.writer != nil {
		x.writer.writePart(x.offset, end-x.offset, start-x.startDTS, sync)
		x.size = end
	}

	x.open = false
	x.hasVideo = false
}

// close writes the footer, if the segment was closed successfully, and closes the file.
func (x *formatMPEGTSIndex) close(complete bool, duration time.Duration) {
	if x == nil || x.writer == nil {
		return
	}

	x.writer.close(complete, x.size, duration)
}
