# Record streams

Live streams be recorded to disk and played back with the following file containers and codecs:

| container | codecs                                                                                                                                                                          |
| --------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| fMP4      | **Video**: AV1, VP9, H265, H264, MPEG-4 Video (H263, Xvid), MPEG-1/2 Video, M-JPEG<br/>**Audio**: Opus, MPEG-4 Audio (AAC), MPEG-1/2 Audio (MP3), AC-3, G711 (PCMA, PCMU), LPCM |
| MPEG-TS   | **Video**: H265, H264, MPEG-4 Video (H263, Xvid), MPEG-1/2 Video<br/>**Audio**: Opus, MPEG-4 Audio (AAC), MPEG-1/2 Audio (MP3), AC-3                                            |

## Usage

To record available streams to disk, set the `record` parameter in the configuration file:

```yml
pathDefaults:
  # Record streams to disk.
  record: yes
```

It's also possible to specify additional parameters:

```yml
pathDefaults:
  # Record streams to disk.
  record: yes
  # Path of recording segments.
  # Extension is added automatically.
  # Available variables are %path (path name), %Y %m %d (year, month, day),
  # %H %M %S (hours, minutes, seconds), %f (microseconds), %z (time zone), %s (unix epoch).
  recordPath: ./recordings/%path/%Y-%m-%d_%H-%M-%S-%f_%z
  # Format of recorded segments.
  # Available formats are "fmp4" (fragmented MP4) and "mpegts" (MPEG-TS).
  recordFormat: fmp4
  # fMP4 segments are concatenation of small MP4 files (parts), each with this duration.
  # MPEG-TS segments are concatenation of 188-bytes packets, flushed to disk with this period.
  # When a system failure occurs, the last part gets lost.
  # Therefore, the part duration is equal to the RPO (recovery point objective).
  recordPartDuration: 1s
  # This prevents RAM exhaustion.
  recordMaxPartSize: 50M
  # Minimum duration of each segment.
  recordSegmentDuration: 1h
  # Close segments when the local time reaches a multiple of this duration,
  # in order to align them to the clock. Set to 0s to disable.
  recordSegmentRoundDuration: 0s
  # Delay the start of a recording until the local time reaches a multiple of this duration,
  # in order to align the first segment to the clock. Set to 0s to disable.
  recordStartRoundDuration: 0s
  # Write an index file next to each segment, with the byte range,
  # start time and keyframe status of each part, and start a new part on video keyframes.
  # The file has the name of the segment with the extension .index.jsonl.
  recordSegmentIndex: no
  # Delete segments after this timespan.
  # Set to 0s to disable automatic deletion.
  recordDeleteAfter: 1d
```

All available recording parameters are listed in the [configuration file](../6-references/1-configuration-file.md).

## Segment index

When `recordSegmentIndex` is enabled, a small index file is written next to each segment, in both the fMP4 and the MPEG-TS format. It lists the byte range, start time and keyframe status of every part of the segment, so that a consumer can read a few seconds of a long segment (for instance with an HTTP range request) without reading and parsing the whole file.

```yml
pathDefaults:
  record: yes
  recordFormat: fmp4
  recordSegmentIndex: yes
```

The index has the name of the segment with its extension replaced by `.index.jsonl`. For instance, the index of `2026-11-05_06-26-05-196523.mp4` is `2026-11-05_06-26-05-196523.index.jsonl`. The index is not listed as a segment by the playback server.

The index is a [JSON Lines](https://jsonlines.org/) file (UTF-8, one JSON value per line) with three kinds of lines. This is the index of a fMP4 segment:

```
{"version":1,"format":"fmp4","init":{"offset":0,"size":1216}}
[1216,183422,0,true]
[184638,90112,1001000000,false]
{"size":274750,"duration":2000000000}
```

and this is the index of a MPEG-TS segment:

```
{"version":1,"format":"mpegts"}
[0,37600,0,true]
[37600,18800,1000000000,false]
{"size":56400,"duration":3000000000}
```

- The first line is the header, an object. `version` is the version of the index format (currently `1`), `format` is the format of the segment (`"fmp4"` or `"mpegts"`). In fMP4 segments, `init` is the byte range of the initialization section (`ftyp` and `moov` boxes) at the beginning of the segment; MPEG-TS segments don't have an initialization section, therefore `init` is not present.

- Each following array is a part, in the order in which parts appear in the segment, and has the elements `[offset, size, start, sync]`:

  - `offset` and `size` are the position and the length of the part in bytes. In fMP4 segments, a part is a `moof` and a `mdat` box. In MPEG-TS segments, a part is the sequence of packets written between two flushes of the buffer, that happen every `recordPartDuration` or when a video keyframe arrives (see below); offsets and sizes are multiples of 188. Parts are contiguous: the offset of the first part is the size of the initialization section (zero in MPEG-TS segments), and the offset of every other part is the offset plus the size of the previous one.
  - `start` is the time (decode time) of the first video sample of the part, or of its first sample when the part holds no video, in nanoseconds from the beginning of the segment. For a `sync` part, it is therefore the time of its keyframe. The `start` of the first part can be greater than zero when the segment begins with audio.
  - `sync` is `true` when a decoder can start decoding at this part, i.e. when the part contains video and the first sample of each video track in the part is a keyframe, or when no video has been received on the stream. `sync` is `false` when the part begins in the middle of a group of pictures, and also when the stream has video but the part holds only audio.

  The duration of a part is not stored: it is the `start` of the next part minus its own `start`, and, for the last part, the `duration` of the footer minus its own `start`.

- The last line is the footer, an object. `size` is the size in bytes of the completed segment (the end of its last part) and `duration` is its duration in nanoseconds. The footer is written when the segment is closed; an index without a footer belongs to a segment that is still being recorded or that was not closed cleanly.

Lines are appended while the segment is recorded, one per part, and the footer is written before the `runOnRecordSegmentComplete` hook is called. Readers must be prepared to handle the following cases:

- a crash can truncate the last line: a last line that is not valid JSON must be ignored;
- elements after the fourth in a part array must be ignored, since columns can be added in the future;
- an index with an unknown `version`, or no index at all, must be treated as if the segment had no index.

When the option is enabled, the recorder also starts a new part every time a video keyframe arrives in a part that began in the middle of a group of pictures, in addition to starting one every `recordPartDuration`. Parts that already begin with a keyframe are not split before `recordPartDuration`. Therefore, a player can start playing at any part with `sync` set to `true`.

In MPEG-TS segments, when the option is enabled, a PAT and a PMT (the tables that describe the tracks) are also written at the beginning of every part, so that each part can be read on its own. This is the only change to the content of the segment: with the option disabled, segments are written as usual.

The index is a convenience: if it cannot be written, a warning is printed and the segment is recorded normally, without an index.

When a segment is deleted by _MediaMTX_ (automatically, through `recordDeleteAfter`, or through the API), its index is deleted too.

## Remote upload

To upload recordings to a remote location, you can use _MediaMTX_ together with [rclone](https://github.com/rclone/rclone), a command line tool that provides file synchronization capabilities with a huge variety of services (including S3, FTP, SMB, Google Drive):

1. Download and install [rclone](https://github.com/rclone/rclone).

2. Configure _rclone_:

   ```sh
   rclone config
   ```

3. Place `rclone` into the `runOnInit` and `runOnRecordSegmentComplete` hooks:

   ```yml
   pathDefaults:
     # this is needed to sync segments after a crash.
     # replace myconfig with the name of the rclone config.
     runOnInit: rclone sync -v ./recordings myconfig:/my-path/recordings

     # this is called when a segment has been finalized.
     # replace myconfig with the name of the rclone config.
     runOnRecordSegmentComplete: rclone sync -v --min-age=1ms ./recordings myconfig:/my-path/recordings
   ```

   If you want to delete local segments after they are uploaded, replace `rclone sync` with `rclone move`.
