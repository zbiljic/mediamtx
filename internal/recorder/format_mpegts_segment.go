package recorder

import (
	"os"
	"path/filepath"
	"time"

	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/recordstore"
)

type formatMPEGTSSegment struct {
	pathFormat2       string
	location          *time.Location
	flush             func() error
	onSegmentCreate   OnSegmentCreateFunc
	onSegmentComplete OnSegmentCompleteFunc
	startDTS          time.Duration
	startNTP          time.Time
	endAfterNTP       time.Time
	log               logger.Writer
	index             *formatMPEGTSIndex

	path      string
	fi        *os.File
	lastFlush time.Duration
	lastDTS   time.Duration
}

func (s *formatMPEGTSSegment) initialize() {
	s.lastFlush = s.startDTS
	s.lastDTS = s.startDTS
}

func (s *formatMPEGTSSegment) close() error {
	err := s.flush()
	if err == nil {
		s.index.endPart()
	}

	if s.fi != nil {
		s.log.Log(logger.Debug, "closing segment %s", s.path)
		err2 := s.fi.Close()
		if err == nil {
			err = err2
		}

		duration := s.lastDTS - s.startDTS
		s.index.close(err2 == nil, duration)

		if err2 == nil {
			s.onSegmentComplete(s.path, duration)
		}
	}

	return err
}

func (s *formatMPEGTSSegment) Write(p []byte) (int, error) {
	if s.fi == nil {
		s.path = recordstore.Path{Start: s.startNTP}.EncodeWithLocation(s.pathFormat2, s.location)
		s.log.Log(logger.Debug, "creating segment %s", s.path)

		err := os.MkdirAll(filepath.Dir(s.path), 0o755)
		if err != nil {
			return 0, err
		}

		fi, err := os.Create(s.path)
		if err != nil {
			return 0, err
		}

		s.onSegmentCreate(s.path)

		s.fi = fi
		s.index.create(s.path)
	}

	return s.fi.Write(p)
}
