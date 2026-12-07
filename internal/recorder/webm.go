package recorder

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/at-wat/ebml-go/mkvcore"
	"github.com/at-wat/ebml-go/webm"
)

// cuesReserved is the space set aside at the front of each file for the seek index. A cue point takes about
// 20 bytes, so this indexes roughly 3000 clusters (8+ hours of video at one keyframe every 10s); a longer file
// keeps a downsampled index.
const cuesReserved = 64 * 1024

// errWaitingForKeyframe means a video frame arrived before the first keyframe and was skipped.
var errWaitingForKeyframe = errors.New("waiting for keyframe")

// webmWriter writes one encoded track (VP8, VP9 or Opus) to a WebM file without re-encoding.
// The file header needs the video dimensions, which come from the first keyframe, so the file is created lazily.
// On close the file gets a seek index (Cues) and its Duration, so browsers can scrub through it.
type webmWriter struct {
	path     string
	mime     string
	channels uint16
	block    webm.BlockWriteCloser
	lastTS   int64
	width    int
	height   int
}

func newWebmWriter(path, mime string, channels uint16) (*webmWriter, error) {
	switch strings.ToLower(mime) {
	case "video/vp8", "video/vp9", "audio/opus":
	default:
		return nil, fmt.Errorf("unsupported codec %s", mime)
	}
	if channels == 0 {
		channels = 2
	}
	return &webmWriter{path: path, mime: strings.ToLower(mime), channels: channels}, nil
}

func (w *webmWriter) isVideo() bool { return strings.HasPrefix(w.mime, "video/") }

// write appends one frame at tsMs milliseconds from the start of the track.
func (w *webmWriter) write(frame []byte, tsMs int64) error {
	keyframe := true
	if w.isVideo() {
		var width, height int
		keyframe, width, height = parseVideoKeyframe(w.mime, frame)
		if w.block == nil && !keyframe {
			return errWaitingForKeyframe
		}
		// The SFU starts a subscriber on a low simulcast layer and steps up, so the resolution grows over the first
		// seconds. Track the largest seen; the file header keeps the first keyframe's (decoders use the bitstream's).
		if keyframe && width*height > w.width*w.height {
			w.width, w.height = width, height
		}
	}
	if w.block == nil {
		if err := w.open(); err != nil {
			return err
		}
	}
	// Timestamps are kept monotonic; the sample builder already orders frames, this guards against RTP glitches.
	if tsMs < w.lastTS {
		tsMs = w.lastTS
	}
	w.lastTS = tsMs
	_, err := w.block.Write(keyframe, tsMs, frame)
	return err
}

func (w *webmWriter) open() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return err
	}
	var entry webm.TrackEntry
	switch w.mime {
	case "audio/opus":
		entry = webm.TrackEntry{
			Name: "audio", TrackNumber: 1, TrackUID: 1, CodecID: "A_OPUS", TrackType: 2,
			CodecPrivate: opusHead(w.channels),
			Audio:        &webm.Audio{SamplingFrequency: 48000, Channels: uint64(w.channels)},
		}
	case "video/vp8", "video/vp9":
		codec := "V_VP8"
		if w.mime == "video/vp9" {
			codec = "V_VP9"
		}
		width, height := w.width, w.height
		if width == 0 || height == 0 {
			width, height = 1280, 720
		}
		entry = webm.TrackEntry{
			Name: "video", TrackNumber: 1, TrackUID: 1, CodecID: codec, TrackType: 1,
			Video: &webm.Video{PixelWidth: uint64(width), PixelHeight: uint64(height)},
		}
	}
	// New clusters start on a keyframe (video) or every few seconds (audio, where every frame is one), and each
	// cluster gets a cue point, so seeking always lands somewhere decodable.
	minCluster := int64(2000)
	if !w.isVideo() {
		minCluster = 5000
	}
	info := &webm.Info{TimecodeScale: 1000000, MuxingApp: "huddle", WritingApp: "huddle"}
	ws, err := webm.NewSimpleBlockWriter(f, []webm.TrackEntry{entry},
		mkvcore.WithSegmentInfo(info),
		mkvcore.WithSeekHead(true),
		mkvcore.WithCues(cuesReserved),
		mkvcore.WithMinMaxClusterDuration(1, minCluster, 0x7FFF),
	)
	if err != nil {
		_ = f.Close()
		return err
	}
	w.block = ws[0]
	return nil
}

// started reports whether any frame has been written (so the file exists).
func (w *webmWriter) started() bool { return w.block != nil }

func (w *webmWriter) close() error {
	if w.block == nil {
		return nil
	}
	return w.block.Close()
}

// opusHead is the Ogg Opus identification header, which Matroska uses as Opus CodecPrivate.
func opusHead(channels uint16) []byte {
	b := make([]byte, 19)
	copy(b, "OpusHead")
	b[8] = 1 // version
	b[9] = byte(channels)
	binary.LittleEndian.PutUint16(b[10:], 0)     // pre-skip
	binary.LittleEndian.PutUint32(b[12:], 48000) // input sample rate (informational)
	binary.LittleEndian.PutUint16(b[16:], 0)     // output gain
	b[18] = 0                                    // channel mapping family
	return b
}

// parseVideoKeyframe reports whether frame is a keyframe and, when the bitstream says, its dimensions.
func parseVideoKeyframe(mime string, frame []byte) (keyframe bool, width, height int) {
	if len(frame) == 0 {
		return false, 0, 0
	}
	switch mime {
	case "video/vp8":
		// RFC 6386 section 9.1: bit 0 of the frame tag is 0 for keyframes, which then carry a start code and size.
		if frame[0]&0x01 != 0 {
			return false, 0, 0
		}
		if len(frame) >= 10 && frame[3] == 0x9d && frame[4] == 0x01 && frame[5] == 0x2a {
			width = int(binary.LittleEndian.Uint16(frame[6:8]) & 0x3fff)
			height = int(binary.LittleEndian.Uint16(frame[8:10]) & 0x3fff)
		}
		return true, width, height
	case "video/vp9":
		// VP9 uncompressed header: frame_marker(2) profile(2, low bit first) [reserved] show_existing(1) frame_type(1).
		// Dimensions sit behind the color config, so they are left to the decoder; the header gets a default.
		b := frame[0]
		profile := int((b>>5)&1) | int((b>>4)&1)<<1
		bit := 3 // show_existing_frame
		if profile == 3 {
			bit = 2
		}
		if (b>>bit)&1 == 1 { // show_existing_frame
			return false, 0, 0
		}
		return (b>>(bit-1))&1 == 0, 0, 0
	}
	return false, 0, 0
}
