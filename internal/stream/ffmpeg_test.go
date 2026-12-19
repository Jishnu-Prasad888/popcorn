package stream

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func testTranscoder(n int) *Transcoder {
	t := NewTranscoder(Config{MaxTranscodes: n}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.toneMap = false
	return t
}

func TestDecideVP8(t *testing.T) {
	src := Source{Container: "webm", Tracks: []Track{{Kind: "video", Codec: "vp8"}, {Kind: "audio", Codec: "vorbis"}}}
	if d := Decide(src, Request{BurnSub: -1}, DefaultClient); d.Method != MethodDirect {
		t.Fatalf("VP8 in WebM = %+v, want direct", d)
	}
	// It cannot be copied into MP4, so any conversion encodes it.
	if d := Decide(src, Request{BurnSub: -1, Force: MethodRemux}, DefaultClient); d.Method != MethodTranscode {
		t.Fatalf("forced remux of VP8 = %+v, want transcode", d)
	}
	src.Container = "mkv"
	if d := Decide(src, Request{BurnSub: -1}, DefaultClient); d.Method != MethodTranscode || len(d.Reasons) == 0 {
		t.Fatalf("VP8 in MKV = %+v, want transcode with a reason", d)
	}
}

func args(t *Transcoder, src Source, req Request) string {
	req.BurnSub = -1
	return strings.Join(t.Args(Job{Path: "in.mkv", Source: src, Request: req,
		Decision: Decision{Method: MethodTranscode}}), " ")
}

func TestArgsTranscode(t *testing.T) {
	tc := testTranscoder(1)
	src := Source{Tracks: []Track{
		{Kind: "video", Codec: "hevc", Width: 3840, Height: 2160, PixFmt: "yuv420p10le"},
		{Kind: "audio", Codec: "truehd", Channels: 8},
	}}
	got := args(tc, src, Request{})
	for _, want := range []string{"min(1920,iw)", "min(1080,ih)", "-ac 6 ", "-maxrate 8000k"} {
		if !strings.Contains(got, want) {
			t.Errorf("software args missing %q: %s", want, got)
		}
	}
	if strings.Contains(got, "-level") || strings.Contains(got, "-b:v") || strings.Contains(got, "tonemap") {
		t.Errorf("unexpected software args: %s", got)
	}
	// Ultra-wide 1080p is narrowed too; plain 1080p is left alone.
	src.Tracks[0].Width, src.Tracks[0].Height = 2560, 1080
	if got := args(tc, src, Request{}); !strings.Contains(got, "min(1920,iw)") {
		t.Errorf("wide video not scaled: %s", got)
	}
	src.Tracks[0].Width = 1920
	if got := args(tc, src, Request{}); strings.Contains(got, "scale=") {
		t.Errorf("1080p scaled: %s", got)
	}

	tc.cfg.VideoEncoder = "h264_v4l2m2m"
	if got := args(tc, src, Request{}); !strings.Contains(got, "-b:v 8000k") {
		t.Errorf("v4l2m2m has no bitrate: %s", got)
	}

	tc.cfg.VideoEncoder, tc.toneMap = "libx264", true
	src.HDR = "HDR10"
	got = args(tc, src, Request{MaxHeight: 720})
	if s, m := strings.Index(got, "scale=w="), strings.Index(got, "tonemap="); s < 0 || m < s {
		t.Errorf("HDR must be scaled, then tone mapped: %s", got)
	}
}

// blockedWriter is a viewer who has stopped reading.
type blockedWriter struct {
	once     sync.Once
	writing  chan struct{}
	released chan struct{}
}

func (w *blockedWriter) Write([]byte) (int, error) {
	w.once.Do(func() { close(w.writing) })
	<-w.released
	return 0, io.ErrClosedPipe
}

func (w *blockedWriter) Interrupt() { close(w.released) }

func makeClip(t *testing.T, codec string) string {
	t.Helper()
	if !Available() {
		t.Skip("ffmpeg is not installed")
	}
	path := filepath.Join(t.TempDir(), "clip.mkv")
	out, err := exec.Command(ffmpegBin(), "-hide_banner", "-loglevel", "error", "-f", "lavfi",
		"-i", "testsrc=s=320x240:d=2", "-c:v", codec, path).CombinedOutput()
	if err != nil {
		t.Skipf("cannot make a test clip: %v: %s", err, out)
	}
	return path
}

func TestStopReleasesStalledStreamSlot(t *testing.T) {
	path := makeClip(t, "mpeg4")
	tc := testTranscoder(1)
	w := &blockedWriter{writing: make(chan struct{}), released: make(chan struct{})}
	job := Job{Path: path, Source: Source{Tracks: []Track{{Kind: "video", Codec: "mpeg4"}}},
		Request: Request{BurnSub: -1}, Decision: Decision{Method: MethodRemux, VideoCopy: true},
		Session: SessionInfo{Session: "u:a"}}
	done := make(chan error, 1)
	go func() { done <- tc.Run(context.Background(), job, w) }()
	select {
	case <-w.writing:
	case <-time.After(10 * time.Second):
		t.Fatal("stream never wrote")
	}
	if tc.HasCapacity(MethodRemux, "u:b") {
		t.Error("remux slot should be taken")
	}
	if !tc.HasCapacity(MethodRemux, "u:a") {
		t.Error("a session's own stream must not count against it")
	}
	if !tc.HasCapacity(MethodTranscode, "u:b") {
		t.Error("a remux must not use up the transcode limit")
	}
	tc.Stop("u:a")
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("stopped stream still holds its slot")
	}
	if !tc.HasCapacity(MethodRemux, "u:b") {
		t.Error("slot not released")
	}
}

func TestSubtitleLegacyEncodingFollowsLanguage(t *testing.T) {
	if !Available() {
		t.Skip("ffmpeg is not installed")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "a.ru.srt")
	// "Привет" in CP1251.
	text := "1\n00:00:00,000 --> 00:00:01,000\n\xcf\xf0\xe8\xe2\xe5\xf2\n"
	if err := os.WriteFile(src, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(dir, "cache", "a.vtt")
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := SubtitleToVTT(context.Background(), src, -1, "rus", cache)
			if err != nil || !strings.Contains(string(got), "Привет") {
				t.Errorf("got %q, %v", got, err)
			}
		}()
	}
	wg.Wait()
	entries, err := os.ReadDir(filepath.Dir(cache))
	if err != nil || len(entries) != 1 {
		t.Fatalf("cache dir = %v, %v; want only the finished file", entries, err)
	}
}

func TestFrame(t *testing.T) {
	path := makeClip(t, "mpeg4")
	dest := filepath.Join(t.TempDir(), "frame.jpg")
	if err := Frame(context.Background(), path, 0.5, 160, dest); err != nil {
		t.Fatal(err)
	}
}

// The filter chains have to be ones ffmpeg accepts.
func TestArgsRunOnFFmpeg(t *testing.T) {
	path := makeClip(t, "mpeg4")
	for _, toneMap := range []bool{false, true} {
		tc := testTranscoder(1)
		if toneMap && !canToneMap() {
			continue
		}
		tc.toneMap = toneMap
		src := Source{HDR: "HDR10", Tracks: []Track{{Kind: "video", Codec: "mpeg4", Width: 320, Height: 240}}}
		var out countingWriter
		err := tc.Run(context.Background(), Job{Path: path, Source: src,
			Request: Request{BurnSub: -1, MaxHeight: 120}, Decision: Decision{Method: MethodTranscode}}, &out)
		if err != nil || out == 0 {
			t.Fatalf("toneMap=%v: %d bytes, %v", toneMap, out, err)
		}
	}
}

type countingWriter int

func (w *countingWriter) Write(p []byte) (int, error) {
	*w += countingWriter(len(p))
	return len(p), nil
}
