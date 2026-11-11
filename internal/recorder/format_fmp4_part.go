package recorder

import (
	"fmt"
	"io"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"

	"github.com/bluenviron/mediamtx/internal/conf"
)

func writePart(
	f io.Writer,
	sequenceNumber uint32,
	partTracks map[*formatFMP4Track]*fmp4.PartTrack,
) error {
	fmp4PartTracks := make([]*fmp4.PartTrack, len(partTracks))
	i := 0
	for _, partTrack := range partTracks {
		fmp4PartTracks[i] = partTrack
		i++
	}

	part := &fmp4.Part{
		SequenceNumber: sequenceNumber,
		Tracks:         fmp4PartTracks,
	}

	var buf seekablebuffer.Buffer
	err := part.Marshal(&buf)
	if err != nil {
		return err
	}

	_, err = f.Write(buf.Bytes())
	return err
}

type formatFMP4Part struct {
	maxPartSize     conf.StringSize
	segmentStartDTS time.Duration
	number          uint32
	startDTS        time.Duration

	partTracks map[*formatFMP4Track]*fmp4.PartTrack
	size       uint64
	endDTS     time.Duration

	videoStartDTS time.Duration
	hasVideoStart bool
}

func (p *formatFMP4Part) initialize() {
	p.partTracks = make(map[*formatFMP4Track]*fmp4.PartTrack)
}

func (p *formatFMP4Part) close(w io.Writer) error {
	return writePart(w, p.number, p.partTracks)
}

func (p *formatFMP4Part) write(track *formatFMP4Track, sample *formatFMP4Sample, dts time.Duration) error {
	size := uint64(len(sample.Payload))
	if (p.size + size) > uint64(p.maxPartSize) {
		return fmt.Errorf("reached maximum part size")
	}
	p.size += size

	partTrack, ok := p.partTracks[track]
	if !ok {
		partTrack = &fmp4.PartTrack{
			ID: track.initTrack.ID,
			BaseTime: uint64(multiplyAndDivide(int64(dts-p.segmentStartDTS),
				int64(track.initTrack.TimeScale), int64(time.Second))),
		}
		p.partTracks[track] = partTrack
	}

	if !p.hasVideoStart && track.initTrack.Codec.IsVideo() {
		p.videoStartDTS = dts
		p.hasVideoStart = true
	}

	partTrack.Samples = append(partTrack.Samples, sample.Sample)

	endDTS := dts + timestampToDuration(int64(sample.Duration), int(track.initTrack.TimeScale))
	if endDTS > p.endDTS {
		p.endDTS = endDTS
	}

	return nil
}

// needsCutBefore returns whether a sample must start a new part instead of joining this one:
// a video keyframe arrives in a part whose video starts in the middle of a GOP.
func (p *formatFMP4Part) needsCutBefore(track *formatFMP4Track, sample *formatFMP4Sample) bool {
	if !track.initTrack.Codec.IsVideo() || sample.IsNonSyncSample {
		return false
	}

	partTrack, ok := p.partTracks[track]
	return ok && partTrack.Samples[0].IsNonSyncSample
}

// isSync returns whether a decoder can start at this part.
func (p *formatFMP4Part) isSync(hasVideo bool) bool {
	videoFound := false

	for track, partTrack := range p.partTracks {
		if track.initTrack.Codec.IsVideo() {
			if partTrack.Samples[0].IsNonSyncSample {
				return false
			}
			videoFound = true
		}
	}

	return videoFound || !hasVideo
}

func (p *formatFMP4Part) duration() time.Duration {
	return p.endDTS - p.startDTS
}

// indexStart returns the time of the part in the segment index:
// the decode time of its first video sample, or of its first sample when it has no video.
func (p *formatFMP4Part) indexStart() time.Duration {
	if p.hasVideoStart {
		return p.videoStartDTS - p.segmentStartDTS
	}
	return p.startDTS - p.segmentStartDTS
}
