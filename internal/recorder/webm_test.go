package recorder

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/at-wat/ebml-go"
	"github.com/at-wat/ebml-go/webm"
)

// A VP8 keyframe header: frame tag (keyframe bit clear), start code, then 640x360.
var vp8Key = []byte{0x50, 0x42, 0x00, 0x9d, 0x01, 0x2a, 0x80, 0x02, 0x68, 0x01, 0xaa, 0xbb}
var vp8Inter = []byte{0x51, 0x42, 0x00, 0xaa, 0xbb}

func TestParseVP8Keyframe(t *testing.T) {
	key, w, h := parseVideoKeyframe("video/vp8", vp8Key)
	if !key || w != 640 || h != 360 {
		t.Fatalf("got key=%v %dx%d, want keyframe 640x360", key, w, h)
	}
	if key, _, _ := parseVideoKeyframe("video/vp8", vp8Inter); key {
		t.Fatal("interframe parsed as keyframe")
	}
}

func TestParseVP9Keyframe(t *testing.T) {
	// frame_marker=10, profile 0, show_existing=0, frame_type=0 (key)
	if key, _, _ := parseVideoKeyframe("video/vp9", []byte{0x80}); !key {
		t.Fatal("vp9 keyframe not detected")
	}
	// frame_type=1 (inter)
	if key, _, _ := parseVideoKeyframe("video/vp9", []byte{0x84}); key {
		t.Fatal("vp9 interframe parsed as keyframe")
	}
}

func TestVideoWriterWaitsForKeyframe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v.webm")
	w, err := newWebmWriter(path, "video/VP8", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.write(vp8Inter, 0); err != errWaitingForKeyframe {
		t.Fatalf("want errWaitingForKeyframe, got %v", err)
	}
	if w.started() {
		t.Fatal("file created before a keyframe")
	}
	for i, f := range [][]byte{vp8Key, vp8Inter, vp8Inter} {
		if err := w.write(f, int64(i*33)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	if w.width != 640 || w.height != 360 {
		t.Fatalf("dimensions %dx%d", w.width, w.height)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(b, []byte{0x1a, 0x45, 0xdf, 0xa3}) || !bytes.Contains(b, []byte("V_VP8")) {
		t.Fatal("output is not a VP8 WebM file")
	}
}

func TestOpusWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.webm")
	w, err := newWebmWriter(path, "audio/opus", 2)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if err := w.write([]byte{0xfc, 0xff, 0xfe}, int64(i*20)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if !bytes.Contains(b, []byte("A_OPUS")) || !bytes.Contains(b, []byte("OpusHead")) {
		t.Fatal("output is not an Opus WebM file")
	}
}

func TestUnsupportedCodec(t *testing.T) {
	if _, err := newWebmWriter("x", "video/h264", 0); err == nil {
		t.Fatal("h264 should be rejected")
	}
}

func TestSafeName(t *testing.T) {
	for in, want := range map[string]string{"guest-ab_C": "guest-ab_C", "../../etc": "etc", "": "x", "a b/c": "a-b-c"} {
		if got := safeName(in); got != want {
			t.Errorf("safeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFinishedFileIsSeekable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v.webm")
	w, err := newWebmWriter(path, "video/vp8", 0)
	if err != nil {
		t.Fatal(err)
	}
	// 6 seconds at 30fps with a keyframe every second.
	for i := 0; i < 180; i++ {
		frame := vp8Inter
		if i%30 == 0 {
			frame = vp8Key
		}
		if err := w.write(frame, int64(i*33)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var doc struct {
		Header  webm.EBMLHeader `ebml:"EBML"`
		Segment webm.Segment    `ebml:"Segment"`
	}
	if err := ebml.Unmarshal(f, &doc); err != nil {
		t.Fatal(err)
	}
	if d := doc.Segment.Info.Duration; d < 5900 || d > 6000 {
		t.Fatalf("duration %v ms, want about 5967", d)
	}
	// Keyframes come every 990ms; a cluster (and cue point) starts on the first keyframe at least 2s after the last.
	var times []uint64
	for _, c := range doc.Segment.Cues.CuePoint {
		times = append(times, c.CueTime)
	}
	if len(times) != 2 || times[0] != 0 || times[1] != 2970 {
		t.Fatalf("cue times %v, want [0 2970]", times)
	}
}
