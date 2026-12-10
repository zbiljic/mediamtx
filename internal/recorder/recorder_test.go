package recorder

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	amp4 "github.com/abema/go-mp4"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	rtspformat "github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	mcodecs "github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts"
	tscodecs "github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts/codecs"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/recordstore"
	"github.com/bluenviron/mediamtx/internal/stream"
	"github.com/bluenviron/mediamtx/internal/test"
	"github.com/bluenviron/mediamtx/internal/unit"
)

func TestRecorder(t *testing.T) {
	desc := &description.Session{Medias: []*description.Media{
		{
			Type: description.MediaTypeVideo,
			Formats: []rtspformat.Format{&rtspformat.H264{
				PayloadTyp:        96,
				PacketizationMode: 1,
			}},
		},
		{
			Type: description.MediaTypeVideo,
			Formats: []rtspformat.Format{&rtspformat.H265{
				PayloadTyp: 96,
			}},
		},
		{
			Type: description.MediaTypeAudio,
			Formats: []rtspformat.Format{&rtspformat.MPEG4Audio{
				PayloadTyp: 96,
				Config: &mpeg4audio.AudioSpecificConfig{
					Type:          2,
					SampleRate:    44100,
					ChannelConfig: 2,
					ChannelCount:  2, //nolint:staticcheck
				},
				SizeLength:       13,
				IndexLength:      3,
				IndexDeltaLength: 3,
			}},
		},
		{
			Type: description.MediaTypeAudio,
			Formats: []rtspformat.Format{&rtspformat.G711{
				PayloadTyp:   8,
				MULaw:        false,
				SampleRate:   8000,
				ChannelCount: 1,
			}},
		},
		{
			Type: description.MediaTypeAudio,
			Formats: []rtspformat.Format{&rtspformat.LPCM{
				PayloadTyp:   96,
				BitDepth:     16,
				SampleRate:   44100,
				ChannelCount: 2,
			}},
		},
	}}

	writeToStream := func(subStream *stream.SubStream, startDTS int64, startNTP time.Time) {
		for i := range 2 {
			pts := startDTS + int64(i)*100*90000/1000
			ntp := startNTP.Add(time.Duration(i*100) * time.Millisecond)

			subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0], &unit.Unit{
				PTS: pts,
				NTP: ntp,
				Payload: unit.PayloadH264{
					test.FormatH264.SPS,
					test.FormatH264.PPS,
					{5}, // IDR
				},
			})

			subStream.WriteUnit(desc.Medias[1], desc.Medias[1].Formats[0], &unit.Unit{
				PTS: pts,
				Payload: unit.PayloadH265{
					{
						0x40, 0x01, 0x0c, 0x01, 0xff, 0xff, 0x01, 0x60,
						0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00, 0x03,
						0x00, 0x00, 0x03, 0x00, 0x78, 0xba, 0x02, 0x40,
					},
					{
						0x42, 0x01, 0x01, 0x01, 0x60, 0x00, 0x00, 0x03,
						0x00, 0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03,
						0x00, 0x78, 0xa0, 0x03, 0xc0, 0x80, 0x11, 0x07,
						0xcb, 0x96, 0xe9, 0x29, 0x30, 0xbc, 0x05, 0xa0,
						0x20, 0x00, 0x00, 0x03, 0x00, 0x20, 0x00, 0x00,
						0x03, 0x03, 0xc1,
					},
					{
						0x44, 0x01, 0xc0, 0x73, 0xc1, 0x89,
					},
					{0x26, 0x1, 0xaf, 0x8, 0x42, 0x23, 0x48, 0x8a, 0x43, 0xe2},
				},
			})

			subStream.WriteUnit(desc.Medias[2], desc.Medias[2].Formats[0], &unit.Unit{
				PTS:     pts * int64(desc.Medias[2].Formats[0].ClockRate()) / 90000,
				Payload: unit.PayloadMPEG4Audio{{1, 2, 3, 4}},
			})

			subStream.WriteUnit(desc.Medias[3], desc.Medias[3].Formats[0], &unit.Unit{
				PTS:     pts * int64(desc.Medias[3].Formats[0].ClockRate()) / 90000,
				Payload: unit.PayloadG711{1, 2, 3, 4},
			})

			subStream.WriteUnit(desc.Medias[4], desc.Medias[4].Formats[0], &unit.Unit{
				PTS:     pts * int64(desc.Medias[4].Formats[0].ClockRate()) / 90000,
				Payload: unit.PayloadLPCM{1, 2, 3, 4},
			})
		}
	}

	for _, ca := range []string{"fmp4", "mpegts"} {
		t.Run(ca, func(t *testing.T) {
			strm := &stream.Stream{
				OrigDesc:          desc,
				WriteQueueSize:    512,
				UDPMaxPayloadSize: 1462,
				Parent:            test.NilLogger,
			}
			err := strm.Initialize()
			require.NoError(t, err)
			defer strm.Close()

			subStream := &stream.SubStream{
				Stream:        strm,
				UseRTPPackets: false,
			}
			err = subStream.Initialize()
			require.NoError(t, err)

			dir := t.TempDir()

			recordPath := filepath.Join(dir, "%path/%Y-%m-%d_%H-%M-%S-%f")

			segCreated := make(chan struct{}, 4)
			segDone := make(chan struct{}, 4)

			var f conf.RecordFormat
			if ca == "fmp4" {
				f = conf.RecordFormatFMP4
			} else {
				f = conf.RecordFormatMPEGTS
			}

			var ext string
			if ca == "fmp4" {
				ext = "mp4"
			} else {
				ext = "ts"
			}

			n := 0

			w := &Recorder{
				location:        time.UTC,
				PathFormat:      recordPath,
				Format:          f,
				PartDuration:    100 * time.Millisecond,
				MaxPartSize:     50 * 1024 * 1024,
				SegmentDuration: 1 * time.Second,
				PathName:        "mypath",
				Stream:          strm,
				OnSegmentCreate: func(segPath string) {
					switch n {
					case 0:
						require.Equal(t, filepath.Join(dir, "mypath", "2008-05-20_22-15-25-000000."+ext), segPath)
					case 1:
						require.Equal(t, filepath.Join(dir, "mypath", "2008-05-20_22-15-27-000000."+ext), segPath)
					default:
						require.Equal(t, filepath.Join(dir, "mypath", "2010-05-20_22-15-25-000000."+ext), segPath)
					}
					segCreated <- struct{}{}
				},
				OnSegmentComplete: func(segPath string, du time.Duration) {
					switch n {
					case 0:
						require.Equal(t, filepath.Join(dir, "mypath", "2008-05-20_22-15-25-000000."+ext), segPath)
						require.Equal(t, 2*time.Second, du)
					case 1:
						require.Equal(t, filepath.Join(dir, "mypath", "2008-05-20_22-15-27-000000."+ext), segPath)
						require.Equal(t, 100*time.Millisecond, du)
					default:
						require.Equal(t, filepath.Join(dir, "mypath", "2010-05-20_22-15-25-000000."+ext), segPath)
						require.Equal(t, 100*time.Millisecond, du)
					}
					n++
					segDone <- struct{}{}
				},
				Parent:       test.NilLogger,
				restartPause: 1 * time.Millisecond,
			}
			w.Initialize()

			writeToStream(subStream,
				50*90000,
				time.Date(2008, 5, 20, 22, 15, 25, 0, time.UTC))

			writeToStream(subStream,
				52*90000,
				time.Date(2008, 5, 20, 22, 15, 27, 0, time.UTC))

			// simulate a write error
			subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0], &unit.Unit{
				PTS: 0,
				Payload: unit.PayloadH264{
					{5}, // IDR
				},
			})

			for range 2 {
				<-segCreated
				<-segDone
			}

			if ca == "fmp4" {
				var init fmp4.Init

				func() {
					f, err2 := os.Open(filepath.Join(dir, "mypath", "2008-05-20_22-15-25-000000."+ext))
					require.NoError(t, err2)
					defer f.Close()

					err2 = init.Unmarshal(f)
					require.NoError(t, err2)
				}()

				require.Equal(t, fmp4.Init{
					Tracks: []*fmp4.InitTrack{
						{
							ID:        1,
							TimeScale: 90000,
							Codec: &mcodecs.H264{
								SPS: test.FormatH264.SPS,
								PPS: test.FormatH264.PPS,
							},
						},
						{
							ID:        2,
							TimeScale: 90000,
							Codec: &mcodecs.H265{
								VPS: []byte{
									0x40, 0x01, 0x0c, 0x01, 0xff, 0xff, 0x01, 0x60,
									0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00, 0x03,
									0x00, 0x00, 0x03, 0x00, 0x78, 0xba, 0x02, 0x40,
								},
								SPS: []byte{
									0x42, 0x01, 0x01, 0x01, 0x60, 0x00, 0x00, 0x03,
									0x00, 0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03,
									0x00, 0x78, 0xa0, 0x03, 0xc0, 0x80, 0x11, 0x07,
									0xcb, 0x96, 0xe9, 0x29, 0x30, 0xbc, 0x05, 0xa0,
									0x20, 0x00, 0x00, 0x03, 0x00, 0x20, 0x00, 0x00,
									0x03, 0x03, 0xc1,
								},
								PPS: []byte{
									0x44, 0x01, 0xc0, 0x73, 0xc1, 0x89,
								},
							},
						},
						{
							ID:        3,
							TimeScale: 44100,
							Codec: &mcodecs.MPEG4Audio{
								Config: mpeg4audio.AudioSpecificConfig{
									Type:          2,
									SampleRate:    44100,
									ChannelCount:  2, //nolint:staticcheck
									ChannelConfig: 2,
								},
							},
						},
						{
							ID:        4,
							TimeScale: 8000,
							Codec: &mcodecs.LPCM{
								BitDepth:     16,
								SampleRate:   8000,
								ChannelCount: 1,
							},
						},
						{
							ID:        5,
							TimeScale: 44100,
							Codec: &mcodecs.LPCM{
								BitDepth:     16,
								SampleRate:   44100,
								ChannelCount: 2,
							},
						},
					},
					UserData: []amp4.IBox{
						&recordstore.Mtxi{
							StreamID: init.UserData[0].(*recordstore.Mtxi).StreamID,
							DTS:      50000000000,
							NTP:      1211321725000000000,
						},
					},
				}, init)

				_, err = os.Stat(filepath.Join(dir, "mypath", "2008-05-20_22-15-27-000000."+ext))
				require.NoError(t, err)
			} else {
				_, err = os.Stat(filepath.Join(dir, "mypath", "2008-05-20_22-15-25-000000."+ext))
				require.NoError(t, err)

				_, err = os.Stat(filepath.Join(dir, "mypath", "2008-05-20_22-15-27-000000."+ext))
				require.NoError(t, err)
			}

			time.Sleep(50 * time.Millisecond)

			writeToStream(subStream,
				300*90000,
				time.Date(2010, 5, 20, 22, 15, 25, 0, time.UTC))

			time.Sleep(50 * time.Millisecond)

			w.Close()

			<-segCreated
			<-segDone

			_, err = os.Stat(filepath.Join(dir, "mypath", "2010-05-20_22-15-25-000000."+ext))
			require.NoError(t, err)

			if ca == "fmp4" {
				var byts []byte
				byts, err = os.ReadFile(filepath.Join(dir, "mypath", "2008-05-20_22-15-25-000000.mp4"))
				require.NoError(t, err)

				var parts fmp4.Parts
				err = parts.Unmarshal(byts)
				require.NoError(t, err)

				for _, part := range parts {
					for _, track := range part.Tracks {
						track.Samples = nil
					}
				}

				require.Equal(t, fmp4.Parts{
					{
						Tracks: []*fmp4.PartTrack{{
							ID: 1,
						}},
					},
					{
						SequenceNumber: 1,
						Tracks: []*fmp4.PartTrack{{
							ID: 2,
						}},
					},
					{
						SequenceNumber: 2,
						Tracks: []*fmp4.PartTrack{{
							ID: 3,
						}},
					},
					{
						SequenceNumber: 3,
						Tracks: []*fmp4.PartTrack{{
							ID: 4,
						}},
					},
					{
						SequenceNumber: 4,
						Tracks: []*fmp4.PartTrack{{
							ID: 5,
						}},
					},
					{
						SequenceNumber: 5,
						Tracks: []*fmp4.PartTrack{{
							ID:       1,
							BaseTime: 9000,
						}},
					},
				}, parts)
			}
		})
	}
}

func TestRecorderFMP4NegativeInitialDTS(t *testing.T) {
	desc := &description.Session{Medias: []*description.Media{
		{
			Type: description.MediaTypeVideo,
			Formats: []rtspformat.Format{&rtspformat.H264{
				PayloadTyp:        96,
				PacketizationMode: 1,
			}},
		},
		{
			Type: description.MediaTypeAudio,
			Formats: []rtspformat.Format{&rtspformat.MPEG4Audio{
				PayloadTyp: 96,
				Config: &mpeg4audio.AudioSpecificConfig{
					Type:          2,
					SampleRate:    44100,
					ChannelConfig: 2,
					ChannelCount:  2, //nolint:staticcheck
				},
				SizeLength:       13,
				IndexLength:      3,
				IndexDeltaLength: 3,
			}},
		},
	}}

	strm := &stream.Stream{
		OrigDesc:          desc,
		WriteQueueSize:    512,
		UDPMaxPayloadSize: 1462,
		Parent:            test.NilLogger,
	}
	err := strm.Initialize()
	require.NoError(t, err)
	defer strm.Close()

	subStream := &stream.SubStream{
		Stream:        strm,
		UseRTPPackets: false,
	}
	err = subStream.Initialize()
	require.NoError(t, err)

	dir := t.TempDir()

	recordPath := filepath.Join(dir, "%path/%Y-%m-%d_%H-%M-%S-%f")

	w := &Recorder{
		location:        time.UTC,
		PathFormat:      recordPath,
		Format:          conf.RecordFormatFMP4,
		PartDuration:    100 * time.Millisecond,
		MaxPartSize:     50 * 1024 * 1024,
		SegmentDuration: 1 * time.Second,
		PathName:        "mypath",
		Stream:          strm,
		Parent:          test.NilLogger,
	}
	w.Initialize()

	for i := range 3 {
		subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0], &unit.Unit{
			PTS: -50*90000/1000 + (int64(i) * 200 * 90000 / 1000),
			NTP: time.Date(2008, 5, 20, 22, 15, 25, 0, time.UTC),
			Payload: unit.PayloadH264{
				test.FormatH264.SPS,
				test.FormatH264.PPS,
				{5}, // IDR
			},
		})

		subStream.WriteUnit(desc.Medias[1], desc.Medias[1].Formats[0], &unit.Unit{
			PTS:     -100*44100/1000 + (int64(i) * 200 * 44100 / 1000),
			Payload: unit.PayloadMPEG4Audio{{1, 2, 3, 4}},
		})
	}

	time.Sleep(50 * time.Millisecond)

	w.Close()

	byts, err := os.ReadFile(filepath.Join(dir, "mypath", "2008-05-20_22-15-25-000000.mp4"))
	require.NoError(t, err)

	var parts fmp4.Parts
	err = parts.Unmarshal(byts)
	require.NoError(t, err)

	found := false

	for _, part := range parts {
		for _, track := range part.Tracks {
			if track.ID == 2 {
				require.Equal(t, uint64(6615), track.BaseTime)
				found = true
			}
		}
	}

	require.True(t, found)
}

func TestRecorderFMP4H264RecoveryPoint(t *testing.T) {
	forma := &rtspformat.H264{
		PayloadTyp:        96,
		PacketizationMode: 1,
		SPS: []byte{
			0x67, 0x64, 0x00, 0x28, 0xac, 0xd9, 0x40, 0x78,
			0x02, 0x27, 0xe5, 0x84, 0x00, 0x00, 0x03, 0x00,
			0x04, 0x00, 0x00, 0x03, 0x00, 0xf0, 0x3c, 0x60,
			0xc6, 0x58,
		},
		PPS: []byte{0x68, 0xce, 0x3c, 0x80},
	}

	desc := &description.Session{Medias: []*description.Media{{
		Type:    description.MediaTypeVideo,
		Formats: []rtspformat.Format{forma},
	}}}

	strm := &stream.Stream{
		OrigDesc:          desc,
		WriteQueueSize:    512,
		UDPMaxPayloadSize: 1462,
		Parent:            test.NilLogger,
	}
	err := strm.Initialize()
	require.NoError(t, err)
	defer strm.Close()

	subStream := &stream.SubStream{
		Stream:        strm,
		UseRTPPackets: false,
	}
	err = subStream.Initialize()
	require.NoError(t, err)

	dir := t.TempDir()

	recordPath := filepath.Join(dir, "%path/%Y-%m-%d_%H-%M-%S-%f")

	w := &Recorder{
		location:        time.UTC,
		PathFormat:      recordPath,
		Format:          conf.RecordFormatFMP4,
		PartDuration:    100 * time.Millisecond,
		MaxPartSize:     50 * 1024 * 1024,
		SegmentDuration: 1 * time.Second,
		PathName:        "mypath",
		Stream:          strm,
		Parent:          test.NilLogger,
	}
	w.Initialize()

	// the stream has no IDR, random access is signaled by a recovery point SEI
	payloads := []unit.PayloadH264{
		{
			{0x06, 0x06, 0x01, 0xc4, 0x80},
			{0x41, 0xe0, 0x04},
		},
		{{0x41, 0x9a, 0x21, 0x6c, 0x45, 0xff}},
		{{0x41, 0x9a, 0x42, 0x3c, 0x21, 0x93}},
		{{0x41, 0x9a, 0x63, 0x49, 0xe1, 0x0f}},
	}

	for i, payload := range payloads {
		subStream.WriteUnit(desc.Medias[0], forma, &unit.Unit{
			PTS:     int64(i) * 3000,
			NTP:     time.Date(2008, 5, 20, 22, 15, 25, 0, time.UTC),
			Payload: payload,
		})
	}

	time.Sleep(50 * time.Millisecond)

	w.Close()

	byts, err := os.ReadFile(filepath.Join(dir, "mypath", "2008-05-20_22-15-25-000000.mp4"))
	require.NoError(t, err)

	var parts fmp4.Parts
	err = parts.Unmarshal(byts)
	require.NoError(t, err)

	var samples []*fmp4.Sample
	for _, part := range parts {
		for _, track := range part.Tracks {
			samples = append(samples, track.Samples...)
		}
	}

	require.Len(t, samples, 3)
	require.False(t, samples[0].IsNonSyncSample)
	require.True(t, samples[1].IsNonSyncSample)
	require.True(t, samples[2].IsNonSyncSample)
}

func TestRecorderFMP4VP9Size(t *testing.T) {
	forma := &rtspformat.VP9{
		PayloadTyp: 96,
	}

	desc := &description.Session{Medias: []*description.Media{{
		Type:    description.MediaTypeVideo,
		Formats: []rtspformat.Format{forma},
	}}}

	strm := &stream.Stream{
		OrigDesc:          desc,
		WriteQueueSize:    512,
		UDPMaxPayloadSize: 1462,
		Parent:            test.NilLogger,
	}
	err := strm.Initialize()
	require.NoError(t, err)
	defer strm.Close()

	subStream := &stream.SubStream{
		Stream:        strm,
		UseRTPPackets: false,
	}
	err = subStream.Initialize()
	require.NoError(t, err)

	dir := t.TempDir()

	recordPath := filepath.Join(dir, "%path/%Y-%m-%d_%H-%M-%S-%f")

	w := &Recorder{
		location:        time.UTC,
		PathFormat:      recordPath,
		Format:          conf.RecordFormatFMP4,
		PartDuration:    100 * time.Millisecond,
		MaxPartSize:     50 * 1024 * 1024,
		SegmentDuration: 1 * time.Second,
		PathName:        "mypath",
		Stream:          strm,
		Parent:          test.NilLogger,
	}
	w.Initialize()

	// key frames of a 1920x804 stream
	for i := range 2 {
		subStream.WriteUnit(desc.Medias[0], forma, &unit.Unit{
			PTS: int64(i) * 3000,
			NTP: time.Date(2008, 5, 20, 22, 15, 25, 0, time.UTC),
			Payload: unit.PayloadVP9{
				0x82, 0x49, 0x83, 0x42, 0x00, 0x77, 0xf0, 0x32,
				0x34, 0x30, 0x38, 0x24, 0x1c, 0x19, 0x40, 0x18,
				0x03, 0x40, 0x5f, 0xb4,
			},
		})
	}

	time.Sleep(50 * time.Millisecond)

	w.Close()

	var init fmp4.Init

	func() {
		f, err2 := os.Open(filepath.Join(dir, "mypath", "2008-05-20_22-15-25-000000.mp4"))
		require.NoError(t, err2)
		defer f.Close()

		err2 = init.Unmarshal(f)
		require.NoError(t, err2)
	}()

	require.Equal(t, []*fmp4.InitTrack{{
		ID:        1,
		TimeScale: 90000,
		Codec: &mcodecs.VP9{
			Width:             1920,
			Height:            804,
			Profile:           0,
			BitDepth:          8,
			ChromaSubsampling: 1,
		},
	}}, init.Tracks)
}

func TestRecorderFMP4MPEG1AudioDuration(t *testing.T) {
	forma := &rtspformat.MPEG1Audio{}

	desc := &description.Session{Medias: []*description.Media{{
		Type:    description.MediaTypeAudio,
		Formats: []rtspformat.Format{forma},
	}}}

	strm := &stream.Stream{
		OrigDesc:          desc,
		WriteQueueSize:    512,
		UDPMaxPayloadSize: 1462,
		Parent:            test.NilLogger,
	}
	err := strm.Initialize()
	require.NoError(t, err)
	defer strm.Close()

	subStream := &stream.SubStream{
		Stream:        strm,
		UseRTPPackets: false,
	}
	err = subStream.Initialize()
	require.NoError(t, err)

	dir := t.TempDir()

	recordPath := filepath.Join(dir, "%path/%Y-%m-%d_%H-%M-%S-%f")

	w := &Recorder{
		location:        time.UTC,
		PathFormat:      recordPath,
		Format:          conf.RecordFormatFMP4,
		PartDuration:    100 * time.Millisecond,
		MaxPartSize:     50 * 1024 * 1024,
		SegmentDuration: 1 * time.Second,
		PathName:        "mypath",
		Stream:          strm,
		Parent:          test.NilLogger,
	}
	w.Initialize()

	// frames of 1152 samples at 44100 Hz are 2351 ticks apart
	for i := range 3 {
		subStream.WriteUnit(desc.Medias[0], forma, &unit.Unit{
			PTS: int64(i) * 2 * 2351,
			NTP: time.Date(2008, 5, 20, 22, 15, 25, 0, time.UTC),
			Payload: unit.PayloadMPEG1Audio{
				{0xff, 0xfb, 0x90, 0x00, 0x00},
				{0xff, 0xfb, 0x90, 0x00, 0x00},
			},
		})
	}

	time.Sleep(50 * time.Millisecond)

	w.Close()

	byts, err := os.ReadFile(filepath.Join(dir, "mypath", "2008-05-20_22-15-25-000000.mp4"))
	require.NoError(t, err)

	var parts fmp4.Parts
	err = parts.Unmarshal(byts)
	require.NoError(t, err)

	var samples []*fmp4.Sample
	for _, part := range parts {
		for _, track := range part.Tracks {
			samples = append(samples, track.Samples...)
		}
	}

	require.Len(t, samples, 5)
	for _, sample := range samples {
		require.Equal(t, uint32(2351), sample.Duration)
	}
}

func TestRecorderMPEGTSOpusChannelCount(t *testing.T) {
	for _, channelCount := range []int{1, 2, 6} {
		t.Run(fmt.Sprintf("%d", channelCount), func(t *testing.T) {
			forma := &rtspformat.Opus{
				PayloadTyp:   96,
				ChannelCount: channelCount,
			}

			desc := &description.Session{Medias: []*description.Media{{
				Type:    description.MediaTypeAudio,
				Formats: []rtspformat.Format{forma},
			}}}

			strm := &stream.Stream{
				OrigDesc:          desc,
				WriteQueueSize:    512,
				UDPMaxPayloadSize: 1462,
				Parent:            test.NilLogger,
			}
			err := strm.Initialize()
			require.NoError(t, err)
			defer strm.Close()

			subStream := &stream.SubStream{
				Stream:        strm,
				UseRTPPackets: false,
			}
			err = subStream.Initialize()
			require.NoError(t, err)

			dir := t.TempDir()

			recordPath := filepath.Join(dir, "%path/%Y-%m-%d_%H-%M-%S-%f")

			w := &Recorder{
				location:        time.UTC,
				PathFormat:      recordPath,
				Format:          conf.RecordFormatMPEGTS,
				PartDuration:    100 * time.Millisecond,
				MaxPartSize:     50 * 1024 * 1024,
				SegmentDuration: 1 * time.Second,
				PathName:        "mypath",
				Stream:          strm,
				Parent:          test.NilLogger,
			}
			w.Initialize()

			for i := range 3 {
				subStream.WriteUnit(desc.Medias[0], forma, &unit.Unit{
					PTS: int64(i) * 960,
					NTP: time.Date(2008, 5, 20, 22, 15, 25, 0, time.UTC),
					Payload: unit.PayloadOpus{
						{0xf8, 0xff, 0xfe},
					},
				})
			}

			time.Sleep(50 * time.Millisecond)

			w.Close()

			byts, err := os.ReadFile(filepath.Join(dir, "mypath", "2008-05-20_22-15-25-000000.ts"))
			require.NoError(t, err)

			r := &mpegts.Reader{R: bytes.NewReader(byts)}
			err = r.Initialize()
			require.NoError(t, err)

			tracks := r.Tracks()
			require.Len(t, tracks, 1)

			codec, ok := tracks[0].Codec.(*tscodecs.Opus)
			require.True(t, ok)
			require.NotNil(t, codec.Desc)
			require.Equal(t, channelCount, codec.Desc.ChannelCount())
		})
	}
}

func TestRecorderFMP4NegativeDTSDiff(t *testing.T) {
	desc := &description.Session{Medias: []*description.Media{
		{
			Type: description.MediaTypeVideo,
			Formats: []rtspformat.Format{&rtspformat.MPEG4Audio{
				PayloadTyp: 96,
				Config: &mpeg4audio.AudioSpecificConfig{
					Type:          2,
					SampleRate:    44100,
					ChannelConfig: 2,
					ChannelCount:  2, //nolint:staticcheck
				},
				SizeLength:       13,
				IndexLength:      3,
				IndexDeltaLength: 3,
			}},
		},
	}}

	strm := &stream.Stream{
		OrigDesc:          desc,
		WriteQueueSize:    512,
		UDPMaxPayloadSize: 1462,
		Parent:            test.NilLogger,
	}
	err := strm.Initialize()
	require.NoError(t, err)
	defer strm.Close()

	subStream := &stream.SubStream{
		Stream:        strm,
		UseRTPPackets: false,
	}
	err = subStream.Initialize()
	require.NoError(t, err)

	dir := t.TempDir()

	recordPath := filepath.Join(dir, "%path/%Y-%m-%d_%H-%M-%S-%f")

	w := &Recorder{
		location:        time.UTC,
		PathFormat:      recordPath,
		Format:          conf.RecordFormatFMP4,
		PartDuration:    100 * time.Millisecond,
		MaxPartSize:     50 * 1024 * 1024,
		SegmentDuration: 2 * time.Second,
		PathName:        "mypath",
		Stream:          strm,
		Parent:          test.NilLogger,
	}
	w.Initialize()

	subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0], &unit.Unit{
		PTS:     44100,
		NTP:     time.Date(2008, 5, 20, 22, 15, 25, 0, time.UTC),
		Payload: unit.PayloadMPEG4Audio{{1, 2}},
	})

	subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0], &unit.Unit{
		PTS:     3 * 44100,
		NTP:     time.Date(2008, 5, 20, 22, 15, 25, 0, time.UTC),
		Payload: unit.PayloadMPEG4Audio{{1, 2}},
	})

	subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0], &unit.Unit{
		PTS:     2 * 44100,
		NTP:     time.Date(2008, 5, 20, 22, 15, 25, 0, time.UTC),
		Payload: unit.PayloadMPEG4Audio{{1, 2}},
	})

	subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0], &unit.Unit{
		PTS:     4 * 44100,
		NTP:     time.Date(2008, 5, 20, 22, 15, 25, 0, time.UTC),
		Payload: unit.PayloadMPEG4Audio{{1, 2}},
	})

	time.Sleep(50 * time.Millisecond)

	w.Close()

	byts, err := os.ReadFile(filepath.Join(dir, "mypath", "2008-05-20_22-15-25-000000.mp4"))
	require.NoError(t, err)

	var parts fmp4.Parts
	err = parts.Unmarshal(byts)
	require.NoError(t, err)

	require.Equal(t, fmp4.Parts{{
		Tracks: []*fmp4.PartTrack{{
			ID: 1,
			Samples: []*fmp4.Sample{
				{
					Payload: []byte{1, 2},
				},
				{
					Duration: 44100,
					Payload:  []byte{1, 2},
				},
			},
		}},
	}}, parts)
}

// TestRecorderFMP4TimestampJump reproduces a stream-time discontinuity (e.g. an
// RTP timestamp jump after packet loss) while absolute time keeps advancing
// normally. The sample preceding the jump must not be given a duration equal to
// the size of the jump, which would otherwise make the recorder report (and
// stamp into the fMP4 header) a multi-hour segment duration before the drift
// detector resets the recording on the following sample.
func TestRecorderFMP4TimestampJump(t *testing.T) {
	desc := &description.Session{Medias: []*description.Media{
		{
			Type: description.MediaTypeVideo,
			Formats: []rtspformat.Format{&rtspformat.H264{
				PayloadTyp:        96,
				PacketizationMode: 1,
			}},
		},
	}}

	strm := &stream.Stream{
		OrigDesc:          desc,
		WriteQueueSize:    512,
		UDPMaxPayloadSize: 1462,
		Parent:            test.NilLogger,
	}
	err := strm.Initialize()
	require.NoError(t, err)
	defer strm.Close()

	subStream := &stream.SubStream{
		Stream:        strm,
		UseRTPPackets: false,
	}
	err = subStream.Initialize()
	require.NoError(t, err)

	dir := t.TempDir()
	recordPath := filepath.Join(dir, "%path/%Y-%m-%d_%H-%M-%S-%f")

	segDone := make(chan struct{}, 10)
	var mutex sync.Mutex
	var reported []time.Duration

	w := &Recorder{
		PathFormat:      recordPath,
		Format:          conf.RecordFormatFMP4,
		PartDuration:    100 * time.Millisecond,
		MaxPartSize:     50 * 1024 * 1024,
		SegmentDuration: 1 * time.Second,
		PathName:        "mypath",
		Stream:          strm,
		OnSegmentComplete: func(_ string, d time.Duration) {
			mutex.Lock()
			reported = append(reported, d)
			mutex.Unlock()
			select {
			case segDone <- struct{}{}:
			default:
			}
		},
		Parent:       test.NilLogger,
		restartPause: 10 * time.Millisecond,
	}
	w.Initialize()

	startNTP := time.Date(2008, 5, 20, 22, 15, 25, 0, time.UTC)

	writeSample := func(dts int64, ntp time.Time) {
		subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0], &unit.Unit{
			PTS: dts,
			NTP: ntp,
			Payload: unit.PayloadH264{
				test.FormatH264.SPS,
				test.FormatH264.PPS,
				{5}, // IDR
			},
		})
	}

	const step = int64(90000 / 10) // 100ms at 90kHz

	// 15 samples, 100ms apart in both stream time and absolute time: crosses the
	// 1s segment boundary, so a well-formed ~1s segment is completed.
	for i := range 15 {
		writeSample(int64(i)*step, startNTP.Add(time.Duration(i)*100*time.Millisecond))
	}

	// A sample whose stream time jumps ~2h ahead while absolute time advances
	// normally -- the RTP-discontinuity signature.
	jumpDTS := int64(15)*step + int64(2*3600)*90000
	writeSample(jumpDTS, startNTP.Add(1600*time.Millisecond))

	// Two further samples to drive the drift-reset path.
	writeSample(jumpDTS+step, startNTP.Add(1700*time.Millisecond))
	writeSample(jumpDTS+2*step, startNTP.Add(1800*time.Millisecond))

	select {
	case <-segDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for a completed segment")
	}

	time.Sleep(100 * time.Millisecond)
	w.Close()

	mutex.Lock()
	defer mutex.Unlock()
	require.NotEmpty(t, reported)
	for _, d := range reported {
		require.Less(t, d, 5*time.Second,
			"segment duration inflated by timestamp jump: %v", d)
	}
}

func TestRecorderSkipTracksPartial(t *testing.T) {
	for _, ca := range []string{"fmp4", "mpegts"} {
		t.Run(ca, func(t *testing.T) {
			desc := &description.Session{Medias: []*description.Media{
				{
					Type:    description.MediaTypeVideo,
					Formats: []rtspformat.Format{&rtspformat.H264{PacketizationMode: 1}},
				},
				{
					Type:    description.MediaTypeVideo,
					Formats: []rtspformat.Format{&rtspformat.VP8{}},
				},
			}}

			strm := &stream.Stream{
				OrigDesc:          desc,
				WriteQueueSize:    512,
				UDPMaxPayloadSize: 1462,
				Parent:            test.NilLogger,
			}
			err := strm.Initialize()
			require.NoError(t, err)
			defer strm.Close()

			subStream := &stream.SubStream{
				Stream:        strm,
				UseRTPPackets: false,
			}
			err = subStream.Initialize()
			require.NoError(t, err)

			dir := t.TempDir()

			recordPath := filepath.Join(dir, "%path/%Y-%m-%d_%H-%M-%S-%f")

			n := 0

			l := test.Logger(func(l logger.Level, format string, args ...any) {
				if n == 0 {
					require.Equal(t, logger.Warn, l)
					require.Equal(t, "[recorder] skipping track 2 (VP8)", fmt.Sprintf(format, args...))
				}
				n++
			})

			var fo conf.RecordFormat
			if ca == "fmp4" {
				fo = conf.RecordFormatFMP4
			} else {
				fo = conf.RecordFormatMPEGTS
			}

			w := &Recorder{
				location:        time.UTC,
				PathFormat:      recordPath,
				Format:          fo,
				PartDuration:    100 * time.Millisecond,
				MaxPartSize:     50 * 1024 * 1024,
				SegmentDuration: 1 * time.Second,
				PathName:        "mypath",
				Stream:          strm,
				Parent:          l,
			}
			w.Initialize()
			defer w.Close()

			require.Equal(t, 2, n)
		})
	}
}

func TestRecorderSkipTracksFull(t *testing.T) {
	for _, ca := range []string{"fmp4", "mpegts"} {
		t.Run(ca, func(t *testing.T) {
			desc := &description.Session{Medias: []*description.Media{
				{
					Type:    description.MediaTypeVideo,
					Formats: []rtspformat.Format{&rtspformat.VP8{}},
				},
			}}

			strm := &stream.Stream{
				OrigDesc:          desc,
				WriteQueueSize:    512,
				UDPMaxPayloadSize: 1462,
				Parent:            test.NilLogger,
			}
			err := strm.Initialize()
			require.NoError(t, err)
			defer strm.Close()

			subStream := &stream.SubStream{
				Stream:        strm,
				UseRTPPackets: false,
			}
			err = subStream.Initialize()
			require.NoError(t, err)

			dir := t.TempDir()

			recordPath := filepath.Join(dir, "%path/%Y-%m-%d_%H-%M-%S-%f")

			n := 0

			l := test.Logger(func(l logger.Level, format string, args ...any) {
				if n == 0 {
					require.Equal(t, logger.Warn, l)
					require.Equal(t, "[recorder] no supported tracks found, skipping recording", fmt.Sprintf(format, args...))
				}
				n++
			})

			var fo conf.RecordFormat
			if ca == "fmp4" {
				fo = conf.RecordFormatFMP4
			} else {
				fo = conf.RecordFormatMPEGTS
			}

			w := &Recorder{
				location:        time.UTC,
				PathFormat:      recordPath,
				Format:          fo,
				PartDuration:    100 * time.Millisecond,
				MaxPartSize:     50 * 1024 * 1024,
				SegmentDuration: 1 * time.Second,
				PathName:        "mypath",
				Stream:          strm,
				Parent:          l,
			}
			w.Initialize()
			defer w.Close()

			require.Equal(t, 1, n)
		})
	}
}

func TestRecorderFMP4SegmentSwitch(t *testing.T) {
	desc := &description.Session{Medias: []*description.Media{
		{
			Type:    description.MediaTypeVideo,
			Formats: []rtspformat.Format{test.FormatH264},
		},
		{
			Type:    description.MediaTypeAudio,
			Formats: []rtspformat.Format{test.FormatMPEG4Audio},
		},
	}}

	strm := &stream.Stream{
		OrigDesc:          desc,
		WriteQueueSize:    512,
		UDPMaxPayloadSize: 1462,
		Parent:            test.NilLogger,
	}
	err := strm.Initialize()
	require.NoError(t, err)
	defer strm.Close()

	subStream := &stream.SubStream{
		Stream:        strm,
		UseRTPPackets: false,
	}
	err = subStream.Initialize()
	require.NoError(t, err)

	dir := t.TempDir()

	n := 0

	w := &Recorder{
		location:        time.UTC,
		PathFormat:      filepath.Join(dir, "%path/%Y-%m-%d_%H-%M-%S-%f"),
		Format:          conf.RecordFormatFMP4,
		PartDuration:    100 * time.Millisecond,
		MaxPartSize:     50 * 1024 * 1024,
		SegmentDuration: 1 * time.Second,
		PathName:        "mypath",
		Stream:          strm,
		Parent:          test.NilLogger,
		OnSegmentCreate: func(segPath string) {
			switch n {
			case 0:
				require.Equal(t, filepath.Join(dir, "mypath", "2008-05-20_22-15-25-000000.mp4"), segPath)
			case 1:
				require.Equal(t, filepath.Join(dir, "mypath", "2008-05-20_22-15-25-700000.mp4"), segPath) // +0.7s
			}
			n++
		},
	}
	w.Initialize()

	pts := 50 * time.Second
	ntp := time.Date(2008, 5, 20, 22, 15, 25, 0, time.UTC)

	subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0], &unit.Unit{
		PTS: int64(pts) * 90000 / int64(time.Second),
		NTP: ntp,
		Payload: unit.PayloadH264{
			{5}, // IDR
		},
	})

	pts += 700 * time.Millisecond
	ntp = ntp.Add(700 * time.Millisecond)

	subStream.WriteUnit(desc.Medias[1], desc.Medias[1].Formats[0], &unit.Unit{ // segment switch should happen here
		PTS:     int64(pts) * 44100 / int64(time.Second),
		NTP:     ntp,
		Payload: unit.PayloadMPEG4Audio{{1, 2}},
	})

	pts += 400 * time.Millisecond
	ntp = ntp.Add(400 * time.Millisecond)

	subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0], &unit.Unit{
		PTS: int64(pts) * 90000 / int64(time.Second),
		NTP: ntp,
		Payload: unit.PayloadH264{
			{5}, // IDR
		},
	})

	pts += 100 * time.Millisecond
	ntp = ntp.Add(100 * time.Millisecond)

	subStream.WriteUnit(desc.Medias[1], desc.Medias[1].Formats[0], &unit.Unit{
		PTS:     int64(pts) * 44100 / int64(time.Second),
		NTP:     ntp,
		Payload: unit.PayloadMPEG4Audio{{3, 4}},
	})

	pts += 400 * time.Millisecond
	ntp = ntp.Add(400 * time.Millisecond)

	subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0], &unit.Unit{
		PTS: int64(pts) * 90000 / int64(time.Second),
		NTP: ntp,
		Payload: unit.PayloadH264{
			{5}, // IDR
		},
	})

	time.Sleep(100 * time.Millisecond)

	w.Close()

	require.Equal(t, 2, n)
}

func TestRecorderTimeDriftDetector(t *testing.T) {
	for _, ca := range []string{"fmp4", "mpegts"} {
		t.Run(ca, func(t *testing.T) {
			desc := &description.Session{Medias: []*description.Media{
				{
					Type: description.MediaTypeVideo,
					Formats: []rtspformat.Format{&rtspformat.H264{
						PayloadTyp:        96,
						PacketizationMode: 1,
					}},
				},
				{
					Type: description.MediaTypeAudio,
					Formats: []rtspformat.Format{&rtspformat.MPEG4Audio{
						PayloadTyp: 96,
						Config: &mpeg4audio.AudioSpecificConfig{
							Type:          2,
							SampleRate:    44100,
							ChannelConfig: 2,
							ChannelCount:  2, //nolint:staticcheck
						},
						SizeLength:       13,
						IndexLength:      3,
						IndexDeltaLength: 3,
					}},
				},
			}}

			strm := &stream.Stream{
				OrigDesc:          desc,
				WriteQueueSize:    512,
				UDPMaxPayloadSize: 1462,
				Parent:            test.NilLogger,
			}
			err := strm.Initialize()
			require.NoError(t, err)
			defer strm.Close()

			subStream := &stream.SubStream{
				Stream:        strm,
				UseRTPPackets: false,
			}
			err = subStream.Initialize()
			require.NoError(t, err)

			dir := t.TempDir()

			recordPath := filepath.Join(dir, "%path/%Y-%m-%d_%H-%M-%S-%f")

			var ext string
			if ca == "fmp4" {
				ext = "mp4"
			} else {
				ext = "ts"
			}

			segCreated := make(chan struct{}, 10)
			segDone := make(chan struct{}, 10)

			var f conf.RecordFormat
			if ca == "fmp4" {
				f = conf.RecordFormatFMP4
			} else {
				f = conf.RecordFormatMPEGTS
			}

			w := &Recorder{
				location:        time.UTC,
				PathFormat:      recordPath,
				Format:          f,
				PartDuration:    100 * time.Millisecond,
				MaxPartSize:     50 * 1024 * 1024,
				SegmentDuration: 1 * time.Second,
				PathName:        "mypath",
				Stream:          strm,
				OnSegmentCreate: func(_ string) {
					select {
					case segCreated <- struct{}{}:
					default:
					}
				},
				OnSegmentComplete: func(_ string, _ time.Duration) {
					select {
					case segDone <- struct{}{}:
					default:
					}
				},
				Parent:       test.NilLogger,
				restartPause: 10 * time.Millisecond,
			}
			w.Initialize()

			// Write initial samples with correct timing
			startDTS := int64(50 * 90000)
			startNTP := time.Date(2008, 5, 20, 22, 15, 25, 0, time.UTC)

			for i := range 3 {
				pts := startDTS + int64(i)*100*90000/1000
				ntp := startNTP.Add(time.Duration(i*100) * time.Millisecond)

				subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0], &unit.Unit{
					PTS: pts,
					NTP: ntp,
					Payload: unit.PayloadH264{
						test.FormatH264.SPS,
						test.FormatH264.PPS,
						{5}, // IDR
					},
				})

				subStream.WriteUnit(desc.Medias[1], desc.Medias[1].Formats[0], &unit.Unit{
					PTS:     pts * int64(desc.Medias[1].Formats[0].ClockRate()) / 90000,
					NTP:     ntp,
					Payload: unit.PayloadMPEG4Audio{{1, 2, 3, 4}},
				})
			}

			// Wait for first segment to be created
			select {
			case <-segCreated:
			case <-time.After(2 * time.Second):
				t.Fatal("timeout waiting for first segment")
			}

			// Write more samples to ensure segment has data
			for i := 3; i < 15; i++ {
				pts := startDTS + int64(i)*100*90000/1000
				ntp := startNTP.Add(time.Duration(i*100) * time.Millisecond)

				subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0], &unit.Unit{
					PTS: pts,
					NTP: ntp,
					Payload: unit.PayloadH264{
						test.FormatH264.SPS,
						test.FormatH264.PPS,
						{5}, // IDR
					},
				})

				subStream.WriteUnit(desc.Medias[1], desc.Medias[1].Formats[0], &unit.Unit{
					PTS:     pts * int64(desc.Medias[1].Formats[0].ClockRate()) / 90000,
					NTP:     ntp,
					Payload: unit.PayloadMPEG4Audio{{1, 2, 3, 4}},
				})
			}

			// Simulate a time drift by advancing NTP time by more than 5 seconds
			// while keeping DTS progression normal (only 100ms forward)
			driftedPTS := startDTS + 15*100*90000/1000
			driftedNTP := startNTP.Add(15*100*time.Millisecond + 6*time.Second) // 6 second drift

			subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0], &unit.Unit{
				PTS: driftedPTS,
				NTP: driftedNTP,
				Payload: unit.PayloadH264{
					test.FormatH264.SPS,
					test.FormatH264.PPS,
					{5}, // IDR
				},
			})

			// Wait for the recorder to detect the drift, complete the segment, and restart
			select {
			case <-segDone:
			case <-time.After(2 * time.Second):
				t.Fatal("timeout waiting for segment completion after drift")
			}

			// Give the recorder time to restart
			time.Sleep(100 * time.Millisecond)

			// Write samples after restart with corrected timing
			restartDTS := int64(60 * 90000)
			restartNTP := time.Date(2008, 5, 20, 22, 15, 35, 0, time.UTC)

			for i := range 3 {
				pts := restartDTS + int64(i)*100*90000/1000
				ntp := restartNTP.Add(time.Duration(i*100) * time.Millisecond)

				subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0], &unit.Unit{
					PTS: pts,
					NTP: ntp,
					Payload: unit.PayloadH264{
						test.FormatH264.SPS,
						test.FormatH264.PPS,
						{5}, // IDR
					},
				})

				subStream.WriteUnit(desc.Medias[1], desc.Medias[1].Formats[0], &unit.Unit{
					PTS:     pts * int64(desc.Medias[1].Formats[0].ClockRate()) / 90000,
					NTP:     ntp,
					Payload: unit.PayloadMPEG4Audio{{1, 2, 3, 4}},
				})
			}

			// Wait for second segment to be created after restart
			select {
			case <-segCreated:
			case <-time.After(2 * time.Second):
				t.Fatal("timeout waiting for segment after restart")
			}

			time.Sleep(50 * time.Millisecond)

			w.Close()

			// Wait for final segment to complete
			select {
			case <-segDone:
			case <-time.After(2 * time.Second):
				// This is not fatal as the final segment may complete during Close()
			}

			// Verify that files were created
			entries, err := os.ReadDir(filepath.Join(dir, "mypath"))
			require.NoError(t, err)
			require.GreaterOrEqual(t, len(entries), 2, "expected at least 2 segments (before and after drift)")

			// Verify files have the expected extension
			for _, entry := range entries {
				require.Equal(t, "."+ext, filepath.Ext(entry.Name()))
			}
		})
	}
}

func TestRecorderSegmentRoundDuration(t *testing.T) {
	for _, format := range []conf.RecordFormat{conf.RecordFormatFMP4, conf.RecordFormatMPEGTS} {
		ext := "mp4"
		if format == conf.RecordFormatMPEGTS {
			ext = "ts"
		}

		for _, ca := range []string{"audio before round time", "segment duration before round time"} {
			t.Run(ext+" "+ca, func(t *testing.T) {
				desc := &description.Session{Medias: []*description.Media{
					{
						Type:    description.MediaTypeVideo,
						Formats: []rtspformat.Format{test.FormatH264},
					},
					{
						Type:    description.MediaTypeAudio,
						Formats: []rtspformat.Format{test.FormatMPEG4Audio},
					},
				}}

				strm := &stream.Stream{
					OrigDesc:          desc,
					WriteQueueSize:    512,
					UDPMaxPayloadSize: 1450,
					Parent:            test.NilLogger,
				}
				err := strm.Initialize()
				require.NoError(t, err)
				defer strm.Close()

				subStream := &stream.SubStream{
					Stream:        strm,
					UseRTPPackets: false,
				}
				err = subStream.Initialize()
				require.NoError(t, err)

				dir := t.TempDir()

				segmentDuration := 1 * time.Hour
				if ca == "segment duration before round time" {
					segmentDuration = 10 * time.Second
				}

				var segments []string

				w := &Recorder{
					location:             time.UTC,
					PathFormat:           filepath.Join(dir, "%path/%Y-%m-%d_%H-%M-%S-%f"),
					Format:               format,
					PartDuration:         100 * time.Millisecond,
					MaxPartSize:          50 * 1024 * 1024,
					SegmentDuration:      segmentDuration,
					SegmentRoundDuration: 10 * time.Second,
					PathName:             "mypath",
					Stream:               strm,
					Parent:               test.NilLogger,
					OnSegmentCreate: func(segPath string) {
						segments = append(segments, filepath.Base(segPath))
					},
				}
				w.Initialize()

				writeVideo := func(pts time.Duration, ntp time.Time) {
					subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0], &unit.Unit{
						PTS: int64(pts) * 90000 / int64(time.Second),
						NTP: ntp,
						Payload: unit.PayloadH264{
							{5}, // IDR
						},
					})
				}

				writeAudio := func(pts time.Duration, ntp time.Time) {
					subStream.WriteUnit(desc.Medias[1], desc.Medias[1].Formats[0], &unit.Unit{
						PTS:     int64(pts) * 44100 / int64(time.Second),
						NTP:     ntp,
						Payload: unit.PayloadMPEG4Audio{{1, 2}},
					})
				}

				var expected []string

				if ca == "audio before round time" {
					// key frames are aligned to the round time and are preceded by audio.
					// The segment that starts with the audio sample before the round time
					// must not be closed at the round time.
					ntp := time.Date(2008, 5, 20, 22, 15, 26, 0, time.UTC)

					for i := range 11 {
						pts := 50*time.Second + time.Duration(i)*time.Second
						writeAudio(pts-20*time.Millisecond, ntp.Add(time.Duration(i)*time.Second-20*time.Millisecond))
						writeVideo(pts, ntp.Add(time.Duration(i)*time.Second))
					}

					if format == conf.RecordFormatFMP4 {
						expected = []string{
							"2008-05-20_22-15-25-980000." + ext,
							"2008-05-20_22-15-29-980000." + ext,
						}
					} else {
						expected = []string{
							"2008-05-20_22-15-25-980000." + ext,
							"2008-05-20_22-15-30-000000." + ext,
						}
					}
				} else {
					// the segment duration is reached slightly before the round time.
					// The segment that starts before the round time must not be closed at the round time.
					ntp := time.Date(2008, 5, 20, 22, 15, 20, 0, time.UTC)

					for i := range 16 {
						sampleNTP := ntp.Add(time.Duration(i) * time.Second)
						if i == 10 {
							sampleNTP = sampleNTP.Add(-10 * time.Millisecond)
						}
						writeVideo(50*time.Second+time.Duration(i)*time.Second, sampleNTP)
					}

					expected = []string{
						"2008-05-20_22-15-20-000000." + ext,
						"2008-05-20_22-15-29-990000." + ext,
					}
				}

				time.Sleep(100 * time.Millisecond)

				w.Close()

				require.Equal(t, expected, segments)
			})
		}
	}
}

func TestRecorderStartRoundDuration(t *testing.T) {
	for _, format := range []conf.RecordFormat{conf.RecordFormatFMP4, conf.RecordFormatMPEGTS} {
		ext := "mp4"
		if format == conf.RecordFormatMPEGTS {
			ext = "ts"
		}

		t.Run(ext, func(t *testing.T) {
			desc := &description.Session{Medias: []*description.Media{
				{
					Type:    description.MediaTypeVideo,
					Formats: []rtspformat.Format{&rtspformat.MPEG4Video{PayloadTyp: 96}},
				},
				{
					Type:    description.MediaTypeAudio,
					Formats: []rtspformat.Format{test.FormatMPEG4Audio},
				},
			}}

			strm := &stream.Stream{
				OrigDesc:          desc,
				WriteQueueSize:    512,
				UDPMaxPayloadSize: 1450,
				Parent:            test.NilLogger,
			}
			err := strm.Initialize()
			require.NoError(t, err)
			defer strm.Close()

			subStream := &stream.SubStream{
				Stream:        strm,
				UseRTPPackets: false,
			}
			err = subStream.Initialize()
			require.NoError(t, err)

			dir := t.TempDir()

			var segments []string
			var warnings []string

			w := &Recorder{
				location:           time.UTC,
				PathFormat:         filepath.Join(dir, "%path/%Y-%m-%d_%H-%M-%S-%f"),
				Format:             format,
				PartDuration:       100 * time.Millisecond,
				MaxPartSize:        50 * 1024 * 1024,
				SegmentDuration:    1 * time.Hour,
				StartRoundDuration: 1 * time.Second,
				PathName:           "mypath",
				Stream:             strm,
				Parent: test.Logger(func(l logger.Level, format string, args ...any) {
					if l >= logger.Warn {
						warnings = append(warnings, fmt.Sprintf(format, args...))
					}
				}),
				OnSegmentCreate: func(segPath string) {
					segments = append(segments, filepath.Base(segPath))
				},
			}
			w.Initialize()

			// 10 fps, a key frame every 2 seconds, each frame is preceded by audio.
			// The round time is 22:15:26, the first key frame after it is at 22:15:27.3
			ntp := time.Date(2008, 5, 20, 22, 15, 25, 300000000, time.UTC)

			for i := range 30 {
				pts := 50*time.Second + time.Duration(i)*100*time.Millisecond
				sampleNTP := ntp.Add(time.Duration(i) * 100 * time.Millisecond)

				subStream.WriteUnit(desc.Medias[1], desc.Medias[1].Formats[0], &unit.Unit{
					PTS:     int64(pts-10*time.Millisecond) * 44100 / int64(time.Second),
					NTP:     sampleNTP.Add(-10 * time.Millisecond),
					Payload: unit.PayloadMPEG4Audio{{1, 2}},
				})

				payload := unit.PayloadMPEG4Video{0, 0, 1, 0xB6, 1, 2, 3}
				if (i % 20) == 0 {
					payload = unit.PayloadMPEG4Video{0, 0, 1, 0xB3, 0, 0, 1, 0xB6, 1, 2, 3}
				}

				subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0], &unit.Unit{
					PTS:     int64(pts) * 90000 / int64(time.Second),
					NTP:     sampleNTP,
					Payload: payload,
				})
			}

			time.Sleep(100 * time.Millisecond)

			w.Close()

			require.Equal(t, []string{"2008-05-20_22-15-27-300000." + ext}, segments)
			require.Empty(t, warnings)

			if format == conf.RecordFormatFMP4 {
				var byts []byte
				byts, err = os.ReadFile(filepath.Join(dir, "mypath", segments[0]))
				require.NoError(t, err)

				var parts fmp4.Parts
				err = parts.Unmarshal(byts)
				require.NoError(t, err)

				// the first sample is the key frame
				require.Equal(t, 1, parts[0].Tracks[0].ID)
				require.Equal(t, uint64(0), parts[0].Tracks[0].BaseTime)
				require.False(t, parts[0].Tracks[0].Samples[0].IsNonSyncSample)

				// audio that precedes the key frame is discarded
				for _, part := range parts {
					for _, track := range part.Tracks {
						if track.ID == 2 {
							require.Equal(t, uint64(90*44100/1000), track.BaseTime)
							return
						}
					}
				}
				t.Fatal("audio track not found")
			}
		})
	}
}

type segmentIndexHeader struct {
	Version int    `json:"version"`
	Format  string `json:"format"`
	Init    struct {
		Offset int64 `json:"offset"`
		Size   int64 `json:"size"`
	} `json:"init"`
}

type segmentIndexPart struct {
	offset int64
	size   int64
	start  time.Duration
	sync   bool
}

type segmentIndexFooter struct {
	Size     int64 `json:"size"`
	Duration int64 `json:"duration"`
}

// parseSegmentIndex splits an index file into header, parts and footer.
// The footer is nil when the file has none.
func parseSegmentIndex(
	t *testing.T,
	byts []byte,
) (*segmentIndexHeader, []segmentIndexPart, *segmentIndexFooter) {
	t.Helper()

	require.NotEmpty(t, byts)
	require.Equal(t, byte('\n'), byts[len(byts)-1])

	lines := bytes.Split(bytes.TrimSuffix(byts, []byte{'\n'}), []byte{'\n'})

	var hdr segmentIndexHeader
	err := json.Unmarshal(lines[0], &hdr)
	require.NoError(t, err)
	lines = lines[1:]

	var ftr *segmentIndexFooter
	if len(lines) != 0 && lines[len(lines)-1][0] == '{' {
		ftr = &segmentIndexFooter{}
		err = json.Unmarshal(lines[len(lines)-1], ftr)
		require.NoError(t, err)
		lines = lines[:len(lines)-1]
	}

	parts := make([]segmentIndexPart, len(lines))
	for i, line := range lines {
		var row []json.RawMessage
		err = json.Unmarshal(line, &row)
		require.NoError(t, err)
		require.Len(t, row, 4)

		err = json.Unmarshal(row[0], &parts[i].offset)
		require.NoError(t, err)
		err = json.Unmarshal(row[1], &parts[i].size)
		require.NoError(t, err)
		var start int64
		err = json.Unmarshal(row[2], &start)
		require.NoError(t, err)
		parts[i].start = time.Duration(start)
		err = json.Unmarshal(row[3], &parts[i].sync)
		require.NoError(t, err)
	}

	return &hdr, parts, ftr
}

// moofOffsets walks the top-level boxes of a segment and returns the offset of each moof.
func moofOffsets(t *testing.T, byts []byte) []int64 {
	t.Helper()

	var ret []int64
	pos := 0

	for pos < len(byts) {
		require.GreaterOrEqual(t, len(byts)-pos, 8)
		size := int(binary.BigEndian.Uint32(byts[pos:]))
		require.GreaterOrEqual(t, size, 8)
		require.LessOrEqual(t, pos+size, len(byts))

		if string(byts[pos+4:pos+8]) == "moof" {
			ret = append(ret, int64(pos))
		}

		pos += size
	}

	return ret
}

type segmentIndexResult struct {
	dir       string
	segPath   string
	duration  time.Duration
	segBytes  []byte
	indexRead []byte // content of the index at the time of OnSegmentComplete
}

// recordSegmentIndexTest records one segment and returns what was written.
func recordSegmentIndexTest(
	t *testing.T,
	desc *description.Session,
	format conf.RecordFormat,
	segmentIndex bool,
	write func(subStream *stream.SubStream),
) *segmentIndexResult {
	t.Helper()

	strm := &stream.Stream{
		OrigDesc:          desc,
		WriteQueueSize:    512,
		UDPMaxPayloadSize: 1450,
		Parent:            test.NilLogger,
	}
	err := strm.Initialize()
	require.NoError(t, err)
	defer strm.Close()

	subStream := &stream.SubStream{
		Stream:        strm,
		UseRTPPackets: false,
	}
	err = subStream.Initialize()
	require.NoError(t, err)

	dir := t.TempDir()

	var mutex sync.Mutex
	var res *segmentIndexResult
	completed := 0

	w := &Recorder{
		location:        time.UTC,
		PathFormat:      filepath.Join(dir, "%path/%Y-%m-%d_%H-%M-%S-%f"),
		Format:          format,
		PartDuration:    1 * time.Second,
		MaxPartSize:     50 * 1024 * 1024,
		SegmentDuration: 1 * time.Hour,
		SegmentIndex:    segmentIndex,
		PathName:        "mypath",
		Stream:          strm,
		Parent:          test.NilLogger,
		OnSegmentComplete: func(segPath string, duration time.Duration) {
			mutex.Lock()
			defer mutex.Unlock()

			completed++
			res = &segmentIndexResult{
				dir:      filepath.Join(dir, "mypath"),
				segPath:  segPath,
				duration: duration,
			}

			if segmentIndex {
				res.indexRead, _ = os.ReadFile(recordstore.SegmentIndexPath(segPath))
			}
		},
	}
	w.Initialize()

	write(subStream)

	time.Sleep(100 * time.Millisecond)

	w.Close()

	mutex.Lock()
	defer mutex.Unlock()

	require.Equal(t, 1, completed)

	res.segBytes, err = os.ReadFile(res.segPath)
	require.NoError(t, err)

	return res
}

// checkSegmentIndex checks the index against the bytes of the segment, and returns the parts.
func checkSegmentIndex(
	t *testing.T,
	res *segmentIndexResult,
	expectedDuration time.Duration,
) []segmentIndexPart {
	t.Helper()

	indexPath := recordstore.SegmentIndexPath(res.segPath)
	require.Equal(t, strings.TrimSuffix(res.segPath, ".mp4")+".index.jsonl", indexPath)

	entries, err := os.ReadDir(res.dir)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	require.Equal(t, []string{filepath.Base(indexPath), filepath.Base(res.segPath)}, names)

	// the index was complete when OnSegmentComplete was called
	hdr, parts, ftr := parseSegmentIndex(t, res.indexRead)

	// and nothing changed afterwards
	byts, err := os.ReadFile(indexPath)
	require.NoError(t, err)
	require.Equal(t, res.indexRead, byts)

	require.Equal(t, 1, hdr.Version)
	require.Equal(t, "fmp4", hdr.Format)
	require.Equal(t, int64(0), hdr.Init.Offset)

	require.NotNil(t, ftr)
	require.Equal(t, int64(len(res.segBytes)), ftr.Size)
	require.Equal(t, int64(res.duration), ftr.Duration)
	require.Equal(t, int64(expectedDuration), ftr.Duration)

	moofs := moofOffsets(t, res.segBytes)
	require.Equal(t, moofs[0], hdr.Init.Size)
	require.Len(t, parts, len(moofs))

	next := hdr.Init.Size
	for i, part := range parts {
		require.Equal(t, moofs[i], part.offset)
		require.Equal(t, next, part.offset)
		require.Greater(t, part.size, int64(0))
		next += part.size
	}
	require.Equal(t, int64(len(res.segBytes)), next)

	return parts
}

func h264IndexUnit(pts time.Duration, ntp time.Time, idr bool) *unit.Unit {
	payload := unit.PayloadH264{{1}}
	if idr {
		payload = unit.PayloadH264{{5}}
	}

	return &unit.Unit{
		PTS:     int64(pts) * 90000 / int64(time.Second),
		NTP:     ntp,
		Payload: payload,
	}
}

func aacIndexUnit(pts time.Duration, ntp time.Time) *unit.Unit {
	return &unit.Unit{
		PTS:     int64(pts) * 44100 / int64(time.Second),
		NTP:     ntp,
		Payload: unit.PayloadMPEG4Audio{{1, 2}},
	}
}

func segmentIndexVideoDesc() *description.Session {
	return &description.Session{Medias: []*description.Media{{
		Type:    description.MediaTypeVideo,
		Formats: []rtspformat.Format{test.FormatH264},
	}}}
}

func segmentIndexAudioVideoDesc() *description.Session {
	return &description.Session{Medias: []*description.Media{
		{
			Type:    description.MediaTypeVideo,
			Formats: []rtspformat.Format{test.FormatH264},
		},
		{
			Type:    description.MediaTypeAudio,
			Formats: []rtspformat.Format{test.FormatMPEG4Audio},
		},
	}}
}

// writeSegmentIndexVideo writes a frame every 200ms from 0 to 3000ms.
func writeSegmentIndexVideo(desc *description.Session, idr func(ms int) bool) func(*stream.SubStream) {
	return func(subStream *stream.SubStream) {
		basePTS := 10 * time.Second
		baseNTP := time.Date(2008, 5, 20, 22, 15, 25, 0, time.UTC)

		for ms := 0; ms <= 3000; ms += 200 {
			d := time.Duration(ms) * time.Millisecond
			subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0],
				h264IndexUnit(basePTS+d, baseNTP.Add(d), idr(ms)))
		}
	}
}

func TestRecorderFMP4SegmentIndex(t *testing.T) {
	desc := segmentIndexVideoDesc()

	// frames every 200ms from 0 to 3000ms, IDR at 0ms and 1400ms.
	// The frame at 3000ms is never written (its duration is unknown).
	// Parts, by the rules of the index:
	// - 0ms: starts on the IDR, ends at 1000ms when duration is reached.
	// - 1000ms: starts in the middle of a GOP, is cut at 1400ms by the IDR.
	// - 1400ms: starts on the IDR, ends at 2400ms when duration is reached.
	// - 2400ms: starts in the middle of a GOP, ends with the segment.
	res := recordSegmentIndexTest(t, desc, conf.RecordFormatFMP4, true,
		writeSegmentIndexVideo(desc, func(ms int) bool { return ms == 0 || ms == 1400 }))

	parts := checkSegmentIndex(t, res, 3000*time.Millisecond)

	require.Len(t, parts, 4)
	expectedStarts := []time.Duration{
		0,
		1000 * time.Millisecond,
		1400 * time.Millisecond,
		2400 * time.Millisecond,
	}
	expectedSync := []bool{true, false, true, false}
	for i, part := range parts {
		require.Equal(t, expectedStarts[i], part.start, "part %d", i)
		require.Equal(t, expectedSync[i], part.sync, "part %d", i)
	}
}

func TestRecorderFMP4SegmentIndexAudioVideo(t *testing.T) {
	for _, ca := range []struct {
		name           string
		idrMS          int
		expectedStarts []time.Duration
		expectedSync   []bool
	}{
		{
			// Write order: V0 A0 V400 A400 V800 A800 V1200 ...
			// - part 1 starts at 0ms and takes V0 A0 V400 A400 V800 (ends at 1200ms);
			//   A800 finds the duration reached and starts part 2.
			// - part 2 starts at 800ms with audio, takes V1200 (not sync) and A1200;
			//   V1600 (IDR) finds a part that began in the middle of a GOP and starts part 3.
			// - part 3 starts at 1600ms on the IDR and takes V1600 A1600 V2000 A2000 V2400 (ends at 2800ms);
			//   A2400 starts part 4.
			// - part 4 starts at 2400ms with audio, takes V2800 (not sync) and A2800.
			// The start of a part is the time of its first video sample:
			// V0 for part 1, V1200 for part 2, V1600 for part 3, V2800 for part 4.
			name:           "keyframe starts a part",
			idrMS:          1600,
			expectedStarts: []time.Duration{0, 1200 * time.Millisecond, 1600 * time.Millisecond, 2800 * time.Millisecond},
			expectedSync:   []bool{true, false, true, false},
		},
		{
			// Same cuts by duration as above, but the IDR at 1200ms arrives in
			// part 2, which so far holds only audio (A800): no extra cut.
			// - part 2 starts at 800ms, takes A800 V1200(IDR) A1200 V1600; sync, since its
			//   first video sample is the IDR; A1600 starts part 3.
			// - part 3 starts at 1600ms with audio, takes V2000 (not sync) A2000 V2400;
			//   A2400 starts part 4.
			// - part 4 starts at 2400ms with audio, takes V2800 (not sync) and A2800.
			// The start of a part is the time of its first video sample:
			// V0 for part 1, V1200 (the IDR) for part 2, V2000 for part 3, V2800 for part 4.
			name:           "keyframe joins part with only audio",
			idrMS:          1200,
			expectedStarts: []time.Duration{0, 1200 * time.Millisecond, 2000 * time.Millisecond, 2800 * time.Millisecond},
			expectedSync:   []bool{true, true, false, false},
		},
	} {
		t.Run(ca.name, func(t *testing.T) {
			desc := segmentIndexAudioVideoDesc()

			res := recordSegmentIndexTest(t, desc, conf.RecordFormatFMP4, true, func(subStream *stream.SubStream) {
				basePTS := 10 * time.Second
				baseNTP := time.Date(2008, 5, 20, 22, 15, 25, 0, time.UTC)

				// video and audio every 400ms, from 0 to 3200ms, video first
				for ms := 0; ms <= 3200; ms += 400 {
					d := time.Duration(ms) * time.Millisecond
					subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0],
						h264IndexUnit(basePTS+d, baseNTP.Add(d), ms == 0 || ms == ca.idrMS))
					subStream.WriteUnit(desc.Medias[1], desc.Medias[1].Formats[0],
						aacIndexUnit(basePTS+d, baseNTP.Add(d)))
				}
			})

			parts := checkSegmentIndex(t, res, 3200*time.Millisecond)

			require.Len(t, parts, 4)
			for i, part := range parts {
				require.Equal(t, ca.expectedStarts[i], part.start, "part %d", i)
				require.Equal(t, ca.expectedSync[i], part.sync, "part %d", i)
			}
		})
	}
}

func TestRecorderFMP4SegmentIndexSegmentStartsWithAudio(t *testing.T) {
	desc := segmentIndexAudioVideoDesc()

	// audio every 400ms from 0 to 3200ms, video every 400ms from 100ms to 3300ms,
	// each audio unit written before the video unit 100ms later, IDR at 100ms only.
	// A track writes a sample when the next one of the same track arrives, so the
	// last unit of each track is never written. Samples are written in this order,
	// each one 400ms long:
	// A0 V100 A400 V500 A800 V900 A1200 V1300 A1600 V1700 A2000 V2100 A2400 V2500 A2800 V2900
	// The segment starts at A0 and ends at 3300ms, when V2900 ends.
	// - part 1 starts at 0ms with audio, takes A0 V100 (IDR) A400 V500 A800 (ends at 1200ms);
	//   V900 finds the duration reached and starts part 2.
	//   Sync, and its start is the time of the IDR, 100ms, not 0ms.
	// - part 2 starts at 900ms, takes V900 (not sync) A1200 V1300 A1600 (ends at 2000ms);
	//   V1700 starts part 3.
	// - part 3 starts at 1700ms, takes V1700 A2000 V2100 A2400 (ends at 2800ms);
	//   V2500 starts part 4.
	// - part 4 starts at 2500ms, takes V2500 A2800 V2900.
	res := recordSegmentIndexTest(t, desc, conf.RecordFormatFMP4, true, func(subStream *stream.SubStream) {
		basePTS := 10 * time.Second
		baseNTP := time.Date(2008, 5, 20, 22, 15, 25, 0, time.UTC)

		for ms := 0; ms <= 3200; ms += 400 {
			d := time.Duration(ms) * time.Millisecond
			subStream.WriteUnit(desc.Medias[1], desc.Medias[1].Formats[0],
				aacIndexUnit(basePTS+d, baseNTP.Add(d)))

			v := d + 100*time.Millisecond
			subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0],
				h264IndexUnit(basePTS+v, baseNTP.Add(v), ms == 0))
		}
	})

	parts := checkSegmentIndex(t, res, 3300*time.Millisecond)

	require.Len(t, parts, 4)
	expectedStarts := []time.Duration{
		100 * time.Millisecond,
		900 * time.Millisecond,
		1700 * time.Millisecond,
		2500 * time.Millisecond,
	}
	expectedSync := []bool{true, false, false, false}
	for i, part := range parts {
		require.Equal(t, expectedStarts[i], part.start, "part %d", i)
		require.Equal(t, expectedSync[i], part.sync, "part %d", i)
	}
}

func TestRecorderFMP4SegmentIndexAllIntra(t *testing.T) {
	desc := segmentIndexVideoDesc()

	// every frame is an IDR: parts are cut every 1000ms and not at every frame
	res := recordSegmentIndexTest(t, desc, conf.RecordFormatFMP4, true,
		writeSegmentIndexVideo(desc, func(int) bool { return true }))

	parts := checkSegmentIndex(t, res, 3000*time.Millisecond)

	require.Len(t, parts, 3)
	for i, part := range parts {
		require.Equal(t, time.Duration(i)*time.Second, part.start)
		require.True(t, part.sync)
	}
}

func TestRecorderFMP4SegmentIndexAudioOnly(t *testing.T) {
	desc := &description.Session{Medias: []*description.Media{{
		Type:    description.MediaTypeAudio,
		Formats: []rtspformat.Format{test.FormatMPEG4Audio},
	}}}

	// a unit every 200ms from 0 to 3000ms, parts are cut every 1000ms
	res := recordSegmentIndexTest(t, desc, conf.RecordFormatFMP4, true, func(subStream *stream.SubStream) {
		baseNTP := time.Date(2008, 5, 20, 22, 15, 25, 0, time.UTC)

		for ms := 0; ms <= 3000; ms += 200 {
			d := time.Duration(ms) * time.Millisecond
			subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0], aacIndexUnit(10*time.Second+d, baseNTP.Add(d)))
		}
	})

	parts := checkSegmentIndex(t, res, 3000*time.Millisecond)

	require.Len(t, parts, 3)
	for i, part := range parts {
		require.Equal(t, time.Duration(i)*time.Second, part.start)
		require.True(t, part.sync)
	}
}

func TestRecorderFMP4SegmentIndexDisabled(t *testing.T) {
	desc := segmentIndexVideoDesc()

	// same input as TestRecorderFMP4SegmentIndex: parts are cut only every
	// 1000ms, at 0ms, 1000ms and 2000ms, and there is no index
	res := recordSegmentIndexTest(t, desc, conf.RecordFormatFMP4, false,
		writeSegmentIndexVideo(desc, func(ms int) bool { return ms == 0 || ms == 1400 }))

	entries, err := os.ReadDir(res.dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, filepath.Base(res.segPath), entries[0].Name())

	require.Len(t, moofOffsets(t, res.segBytes), 3)
}

var errStopReading = errors.New("stop reading")

// checkSegmentIndexMPEGTS checks the index of a MPEG-TS segment against the bytes of the segment,
// and returns the parts. firstDTS is the time of the first unit of the segment.
func checkSegmentIndexMPEGTS(
	t *testing.T,
	res *segmentIndexResult,
	expectedDuration time.Duration,
	firstDTS time.Duration,
	hasVideo bool,
	hasAudio bool,
) []segmentIndexPart {
	t.Helper()

	indexPath := recordstore.SegmentIndexPath(res.segPath)
	require.Equal(t, strings.TrimSuffix(res.segPath, ".ts")+".index.jsonl", indexPath)

	entries, err := os.ReadDir(res.dir)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	require.Equal(t, []string{filepath.Base(indexPath), filepath.Base(res.segPath)}, names)

	return checkSegmentIndexMPEGTSContent(t, res, expectedDuration, firstDTS, hasVideo, hasAudio)
}

// checkSegmentIndexMPEGTSContent is checkSegmentIndexMPEGTS without the check of the directory.
func checkSegmentIndexMPEGTSContent(
	t *testing.T,
	res *segmentIndexResult,
	expectedDuration time.Duration,
	firstDTS time.Duration,
	hasVideo bool,
	hasAudio bool,
) []segmentIndexPart {
	t.Helper()

	const packetSize = 188

	indexPath := recordstore.SegmentIndexPath(res.segPath)

	// the index was complete when OnSegmentComplete was called
	hdr, parts, ftr := parseSegmentIndex(t, res.indexRead)

	// and nothing changed afterwards
	byts, err := os.ReadFile(indexPath)
	require.NoError(t, err)
	require.Equal(t, res.indexRead, byts)

	// there is no init member
	require.Equal(t, `{"version":1,"format":"mpegts"}`, string(bytes.SplitN(res.indexRead, []byte{'\n'}, 2)[0]))
	require.Equal(t, 1, hdr.Version)
	require.Equal(t, "mpegts", hdr.Format)

	require.NotNil(t, ftr)
	require.Equal(t, int64(len(res.segBytes)), ftr.Size)
	require.Equal(t, int64(res.duration), ftr.Duration)
	require.Equal(t, int64(expectedDuration), ftr.Duration)

	require.Equal(t, 0, len(res.segBytes)%packetSize)
	require.NotEmpty(t, parts)

	next := int64(0)
	for i, part := range parts {
		require.Equal(t, next, part.offset, "part %d", i)
		require.Greater(t, part.size, int64(0), "part %d", i)
		require.Equal(t, int64(0), part.offset%packetSize, "part %d", i)
		require.Equal(t, int64(0), part.size%packetSize, "part %d", i)
		next += part.size
	}
	require.Equal(t, int64(len(res.segBytes)), next)

	pid := func(pkt []byte) int {
		return int(pkt[1]&0x1f)<<8 | int(pkt[2])
	}

	for i, part := range parts {
		// every part begins with a PAT and a PMT
		pat := res.segBytes[part.offset : part.offset+packetSize]
		require.Equal(t, byte(0x47), pat[0], "part %d", i)
		require.Equal(t, 0, pid(pat), "part %d", i)
		require.Equal(t, byte(0), pat[4], "part %d", i) // pointer field
		require.Equal(t, byte(0), pat[5], "part %d", i) // table ID of a PAT
		pmtPID := int(pat[15]&0x1f)<<8 | int(pat[16])   // PID of the first program

		pmt := res.segBytes[part.offset+packetSize : part.offset+2*packetSize]
		require.Equal(t, byte(0x47), pmt[0], "part %d", i)
		require.Equal(t, pmtPID, pid(pmt), "part %d", i)
		require.Equal(t, byte(2), pmt[5], "part %d", i) // table ID of a PMT

		// every part can be read on its own
		r := &mpegts.Reader{R: bytes.NewReader(res.segBytes[part.offset : part.offset+part.size])}
		err = r.Initialize()
		require.NoError(t, err, "part %d", i)

		var videoTrack *mpegts.Track
		videos := 0
		for _, track := range r.Tracks() {
			if track.Codec.IsVideo() {
				videoTrack = track
				videos++
			}
		}
		require.Equal(t, map[bool]int{false: 0, true: 1}[hasVideo], videos, "part %d", i)
		require.Len(t, r.Tracks(), videos+map[bool]int{false: 0, true: 1}[hasAudio], "part %d", i)

		if videoTrack == nil {
			continue
		}

		// the first video access unit is an IDR exactly when the part is sync,
		// and its time is the start of the part
		found := false
		var firstIDR bool
		var firstVideoDTS time.Duration

		r.OnDataH264(videoTrack, func(_ int64, dts int64, au [][]byte) error {
			found = true
			firstIDR = h264.IsRandomAccess(au)
			firstVideoDTS = timestampToDuration(dts, 90000)
			return errStopReading
		})

		for {
			err = r.Read()
			if err != nil {
				break
			}
		}
		require.ErrorIs(t, err, errStopReading, "part %d", i)
		require.True(t, found, "part %d", i)

		require.Equal(t, part.sync, firstIDR, "part %d", i)
		require.Equal(t, part.start, firstVideoDTS-firstDTS, "part %d", i)
	}

	return parts
}

func TestRecorderMPEGTSSegmentIndex(t *testing.T) {
	desc := segmentIndexVideoDesc()

	// frames every 200ms from 0 to 3000ms, IDR at 0ms and 1400ms.
	// Unlike fMP4, the frame at 3000ms is written. A frame takes one packet.
	// Parts, by the rules of the index:
	// - 0ms: starts on the IDR, takes the frames from 0ms to 800ms, ends at 1000ms when duration is reached.
	//   It has the PAT and PMT written by the muxer at its beginning: 2 + 5 packets.
	// - 1000ms: starts in the middle of a GOP, takes 1000ms and 1200ms, is cut at 1400ms by the IDR.
	//   Explicit PAT and PMT: 2 + 2 packets.
	// - 1400ms: starts on the IDR, takes the frames from 1400ms to 2200ms, ends at 2400ms when duration is reached.
	//   Explicit PAT and PMT, then the muxer writes them again because of the IDR: 2 + 2 + 5 packets.
	// - 2400ms: starts in the middle of a GOP, takes the frames from 2400ms to 3000ms, ends with the segment.
	//   Explicit PAT and PMT: 2 + 4 packets.
	res := recordSegmentIndexTest(t, desc, conf.RecordFormatMPEGTS, true,
		writeSegmentIndexVideo(desc, func(ms int) bool { return ms == 0 || ms == 1400 }))

	require.Equal(t, ".ts", filepath.Ext(res.segPath))

	parts := checkSegmentIndexMPEGTS(t, res, 3000*time.Millisecond, 10*time.Second, true, false)

	require.Len(t, parts, 4)
	expectedStarts := []time.Duration{
		0,
		1000 * time.Millisecond,
		1400 * time.Millisecond,
		2400 * time.Millisecond,
	}
	expectedSync := []bool{true, false, true, false}
	expectedSizes := []int64{7 * 188, 4 * 188, 9 * 188, 6 * 188}
	for i, part := range parts {
		require.Equal(t, expectedStarts[i], part.start, "part %d", i)
		require.Equal(t, expectedSync[i], part.sync, "part %d", i)
		require.Equal(t, expectedSizes[i], part.size, "part %d", i)
	}
}

func TestRecorderMPEGTSSegmentIndexAllIntra(t *testing.T) {
	desc := segmentIndexVideoDesc()

	// every frame is an IDR: parts are cut every 1000ms and not at every frame.
	// Unlike fMP4, the frame at 3000ms is written, and it finds the duration reached
	// since the part started at 2000ms: it is the only frame of the fourth part.
	res := recordSegmentIndexTest(t, desc, conf.RecordFormatMPEGTS, true,
		writeSegmentIndexVideo(desc, func(int) bool { return true }))

	parts := checkSegmentIndexMPEGTS(t, res, 3000*time.Millisecond, 10*time.Second, true, false)

	require.Len(t, parts, 4)
	for i, part := range parts {
		require.Equal(t, time.Duration(i)*time.Second, part.start)
		require.True(t, part.sync)
	}
}

func TestRecorderMPEGTSSegmentIndexAudioOnly(t *testing.T) {
	desc := &description.Session{Medias: []*description.Media{{
		Type:    description.MediaTypeAudio,
		Formats: []rtspformat.Format{test.FormatMPEG4Audio},
	}}}

	// a unit every 200ms from 0 to 3000ms, parts are cut every 1000ms.
	// Unlike fMP4, the unit at 3000ms is written, and it is the only one of the fourth part.
	res := recordSegmentIndexTest(t, desc, conf.RecordFormatMPEGTS, true, func(subStream *stream.SubStream) {
		baseNTP := time.Date(2008, 5, 20, 22, 15, 25, 0, time.UTC)

		for ms := 0; ms <= 3000; ms += 200 {
			d := time.Duration(ms) * time.Millisecond
			subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0], aacIndexUnit(10*time.Second+d, baseNTP.Add(d)))
		}
	})

	parts := checkSegmentIndexMPEGTS(t, res, 3000*time.Millisecond, 10*time.Second, false, true)

	require.Len(t, parts, 4)
	for i, part := range parts {
		require.Equal(t, time.Duration(i)*time.Second, part.start)
		require.True(t, part.sync)
	}
}

func TestRecorderMPEGTSSegmentIndexAudioFirst(t *testing.T) {
	desc := segmentIndexAudioVideoDesc()

	// audio every 400ms from 0 to 3200ms, video every 400ms from 100ms to 3300ms,
	// each audio unit written before the video unit 100ms later, IDR at 100ms and 1700ms.
	// Units are written as soon as they arrive, in this order:
	// A0 V100 A400 V500 A800 V900 A1200 V1300 A1600 V1700 A2000 V2100 A2400 V2500 A2800 V2900 A3200 V3300
	// The segment starts at A0 and ends at 3300ms.
	// - part 1 starts at 0ms with audio, takes A0 V100 (IDR) A400 V500 A800 V900;
	//   A1200 finds the duration reached and starts part 2.
	//   Sync, and its start is the time of the IDR, 100ms, not 0ms.
	// - part 2 starts at 1200ms, takes A1200 V1300 (not sync) A1600;
	//   V1700 (IDR) finds a part that began in the middle of a GOP and starts part 3.
	//   Not sync, start 1300ms.
	// - part 3 starts at 1700ms on the IDR, takes V1700 A2000 V2100 A2400 V2500;
	//   A2800 finds the duration reached and starts part 4. Sync, start 1700ms.
	// - part 4 starts at 2800ms with audio, takes A2800 V2900 (not sync) A3200 V3300.
	//   Not sync, start 2900ms.
	res := recordSegmentIndexTest(t, desc, conf.RecordFormatMPEGTS, true, func(subStream *stream.SubStream) {
		basePTS := 10 * time.Second
		baseNTP := time.Date(2008, 5, 20, 22, 15, 25, 0, time.UTC)

		for ms := 0; ms <= 3200; ms += 400 {
			d := time.Duration(ms) * time.Millisecond
			subStream.WriteUnit(desc.Medias[1], desc.Medias[1].Formats[0],
				aacIndexUnit(basePTS+d, baseNTP.Add(d)))

			v := d + 100*time.Millisecond
			subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0],
				h264IndexUnit(basePTS+v, baseNTP.Add(v), ms == 0 || ms == 1600))
		}
	})

	parts := checkSegmentIndexMPEGTS(t, res, 3300*time.Millisecond, 10*time.Second, true, true)

	require.Len(t, parts, 4)
	expectedStarts := []time.Duration{
		100 * time.Millisecond,
		1300 * time.Millisecond,
		1700 * time.Millisecond,
		2900 * time.Millisecond,
	}
	expectedSync := []bool{true, false, true, false}
	for i, part := range parts {
		require.Equal(t, expectedStarts[i], part.start, "part %d", i)
		require.Equal(t, expectedSync[i], part.sync, "part %d", i)
	}
}

func TestRecorderMPEGTSSegmentIndexDisabled(t *testing.T) {
	desc := segmentIndexVideoDesc()

	// same input as TestRecorderMPEGTSSegmentIndex, without index: no index file,
	// no extra tables (only the ones the muxer writes by itself: at the beginning
	// and at the IDR at 1400ms) and no extra part (16 frames, one packet each)
	res := recordSegmentIndexTest(t, desc, conf.RecordFormatMPEGTS, false,
		writeSegmentIndexVideo(desc, func(ms int) bool { return ms == 0 || ms == 1400 }))

	entries, err := os.ReadDir(res.dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, filepath.Base(res.segPath), entries[0].Name())

	require.Equal(t, (2+2+16)*188, len(res.segBytes))
}

func TestRecorderMPEGTSSegmentIndexTwoSegments(t *testing.T) {
	desc := segmentIndexVideoDesc()

	strm := &stream.Stream{
		OrigDesc:          desc,
		WriteQueueSize:    512,
		UDPMaxPayloadSize: 1450,
		Parent:            test.NilLogger,
	}
	err := strm.Initialize()
	require.NoError(t, err)
	defer strm.Close()

	subStream := &stream.SubStream{
		Stream:        strm,
		UseRTPPackets: false,
	}
	err = subStream.Initialize()
	require.NoError(t, err)

	dir := t.TempDir()

	var mutex sync.Mutex
	var results []*segmentIndexResult

	w := &Recorder{
		location:        time.UTC,
		PathFormat:      filepath.Join(dir, "%path/%Y-%m-%d_%H-%M-%S-%f"),
		Format:          conf.RecordFormatMPEGTS,
		PartDuration:    1 * time.Second,
		MaxPartSize:     50 * 1024 * 1024,
		SegmentDuration: 2 * time.Second,
		SegmentIndex:    true,
		PathName:        "mypath",
		Stream:          strm,
		Parent:          test.NilLogger,
		OnSegmentComplete: func(segPath string, duration time.Duration) {
			mutex.Lock()
			defer mutex.Unlock()

			indexRead, _ := os.ReadFile(recordstore.SegmentIndexPath(segPath))
			results = append(results, &segmentIndexResult{
				segPath:   segPath,
				duration:  duration,
				indexRead: indexRead,
			})
		},
	}
	w.Initialize()

	// every frame is an IDR. Frames every 200ms from 0 to 3000ms.
	// - segment 1 starts at 0ms. The frame at 2000ms finds the segment duration reached and
	//   starts segment 2; the duration of segment 1 is 2000ms.
	//   Parts: 0ms (0ms to 800ms) and 1000ms (1000ms to 1800ms).
	// - segment 2 starts at 2000ms. Parts: 2000ms (2000ms to 2800ms) and 3000ms (3000ms).
	//   Its duration is 1000ms.
	// Each segment has its own offsets, starting from 0.
	basePTS := 10 * time.Second
	baseNTP := time.Date(2008, 5, 20, 22, 15, 25, 0, time.UTC)

	for ms := 0; ms <= 3000; ms += 200 {
		d := time.Duration(ms) * time.Millisecond
		subStream.WriteUnit(desc.Medias[0], desc.Medias[0].Formats[0],
			h264IndexUnit(basePTS+d, baseNTP.Add(d), true))
	}

	time.Sleep(100 * time.Millisecond)

	w.Close()

	mutex.Lock()
	defer mutex.Unlock()

	require.Len(t, results, 2)

	entries, err := os.ReadDir(filepath.Join(dir, "mypath"))
	require.NoError(t, err)
	require.Len(t, entries, 4)

	for i, ca := range []struct {
		duration       time.Duration
		firstDTS       time.Duration
		expectedStarts []time.Duration
	}{
		{
			2000 * time.Millisecond,
			10 * time.Second,
			[]time.Duration{0, 1000 * time.Millisecond},
		},
		{
			1000 * time.Millisecond,
			12 * time.Second,
			[]time.Duration{0, 1000 * time.Millisecond},
		},
	} {
		res := results[i]

		var err2 error
		res.segBytes, err2 = os.ReadFile(res.segPath)
		require.NoError(t, err2)

		parts := checkSegmentIndexMPEGTSContent(t, res, ca.duration, ca.firstDTS, true, false)

		require.Len(t, parts, 2, "segment %d", i)
		for j, part := range parts {
			require.Equal(t, ca.expectedStarts[j], part.start, "segment %d part %d", i, j)
			require.True(t, part.sync, "segment %d part %d", i, j)
		}
	}
}
