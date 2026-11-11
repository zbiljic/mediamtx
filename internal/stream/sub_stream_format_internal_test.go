package stream

import (
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/pion/rtp"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/unit"
)

func TestStreamRTPPacketsNTP(t *testing.T) {
	desc := &description.Session{Medias: []*description.Media{
		{
			Type: description.MediaTypeAudio,
			Formats: []format.Format{&format.MPEG4Audio{
				PayloadTyp: 96,
				Config: &mpeg4audio.AudioSpecificConfig{
					Type:          mpeg4audio.ObjectTypeAACLC,
					SampleRate:    48000,
					ChannelConfig: 2,
				},
				SizeLength:       13,
				IndexLength:      3,
				IndexDeltaLength: 3,
			}},
		},
	}}

	strm := &Stream{
		OrigDesc:          desc,
		WriteQueueSize:    512,
		UDPMaxPayloadSize: 1450,
		Parent:            nilLogger{},
	}
	err := strm.Initialize()
	require.NoError(t, err)
	defer strm.Close()

	type entry struct {
		timestamp uint32
		ntp       time.Time
	}
	var entries []entry

	strm.medias[desc.Medias[0]].writeRTSP = func(_ *description.Media, pkts []*rtp.Packet, ntp time.Time) {
		for _, pkt := range pkts {
			entries = append(entries, entry{pkt.Timestamp, ntp})
		}
	}

	subStream := &SubStream{
		Stream:        strm,
		UseRTPPackets: false,
	}
	err = subStream.Initialize()
	require.NoError(t, err)

	ntp := time.Date(2026, 11, 11, 10, 0, 0, 0, time.UTC)

	// a unit with several access units that do not fit into a single RTP packet
	subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0], &unit.Unit{
		PTS: 48000,
		NTP: ntp,
		Payload: unit.PayloadMPEG4Audio{
			make([]byte, 500),
			make([]byte, 500),
			make([]byte, 500),
			make([]byte, 500),
		},
	})

	// each packet carries the absolute time of its own timestamp
	require.Len(t, entries, 2)
	require.Equal(t, ntp, entries[0].ntp)
	require.Equal(t, uint32(2*mpeg4audio.SamplesPerAccessUnit), entries[1].timestamp-entries[0].timestamp)
	require.Equal(t, ntp.Add(2*mpeg4audio.SamplesPerAccessUnit*time.Second/48000), entries[1].ntp)
}

type nilLogger struct{}

func (nilLogger) Log(logger.Level, string, ...any) {}
