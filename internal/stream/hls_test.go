package stream

import (
	"context"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func hlsTest(t *testing.T, cfg Config) (*Transcoder, Job) {
	t.Helper()
	if !Available() {
		t.Skip("ffmpeg is not installed")
	}
	clip := filepath.Join(t.TempDir(), "long.mkv")
	out, err := exec.Command(ffmpegBin(), "-hide_banner", "-loglevel", "error", "-f", "lavfi",
		"-i", "testsrc=s=320x240:r=24:d=120", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-g", "48",
		clip).CombinedOutput()
	if err != nil {
		t.Skipf("cannot make a test clip: %v: %s", err, out)
	}
	if cfg.HLSDir == "" {
		cfg.HLSDir = t.TempDir()
	}
	tc := NewTranscoder(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(tc.StopAll)
	return tc, Job{Path: clip, Source: Source{Tracks: []Track{{Kind: "video", Codec: "h264"}}},
		Request: Request{BurnSub: -1}, Decision: Decision{Method: MethodRemux, VideoCopy: true},
		Session: SessionInfo{Session: "u:a", UserID: "u"}}
}

func startHLS(t *testing.T, tc *Transcoder, j Job) *HLSSession {
	t.Helper()
	s, err := tc.StartHLS("q", "f", j)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Playlist(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	return s
}

func fetch(s *HLSSession, i int) error {
	f, err := s.Open("s" + strconv.Itoa(i) + ".m4s")
	if err == nil {
		_ = f.Close()
	}
	return err
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
	}
}

// AAC in MPEG-TS has to be reframed to be copied into MP4.
func TestCopyAACFromTransportStream(t *testing.T) {
	if !Available() {
		t.Skip("ffmpeg is not installed")
	}
	for _, name := range []string{"a.ts", "a.mkv"} {
		clip := filepath.Join(t.TempDir(), name)
		out, err := exec.Command(ffmpegBin(), "-hide_banner", "-loglevel", "error", "-f", "lavfi",
			"-i", "sine=d=2", "-c:a", "aac", clip).CombinedOutput()
		if err != nil {
			t.Skipf("cannot make a test clip: %v: %s", err, out)
		}
		var n countingWriter
		err = testTranscoder(1).Run(context.Background(), Job{Path: clip,
			Source:   Source{Tracks: []Track{{Kind: "audio", Codec: "aac", Channels: 1}}},
			Request:  Request{BurnSub: -1},
			Decision: Decision{Method: MethodRemux, VideoCopy: true, AudioCopy: true}}, &n)
		if err != nil || n == 0 {
			t.Errorf("%s: %d bytes, %v", name, n, err)
		}
	}
}

// After a seek the audio can start before the picture's first keyframe. The
// playlist has to count that, or players cut off the end of every segment.
func TestHLSCountsAudioLeadIn(t *testing.T) {
	tc, job := hlsTest(t, Config{})
	clip := filepath.Join(t.TempDir(), "lead.ts")
	out, err := exec.Command(ffmpegBin(), "-hide_banner", "-loglevel", "error", "-i", job.Path,
		"-f", "lavfi", "-i", "sine=d=120", "-t", "20", "-c:v", "copy", "-c:a", "aac", clip).CombinedOutput()
	if err != nil {
		t.Skipf("cannot make a test clip: %v: %s", err, out)
	}
	job.Path, job.Start = clip, 10.2
	job.Source.Tracks = append(job.Source.Tracks, Track{Kind: "audio", Codec: "aac", Channels: 1})
	job.Decision.AudioCopy = true
	s := startHLS(t, tc, job)
	eventually(t, "not finished", func() bool { _, _, done := s.Available(); return done })
	list, err := s.Playlist(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	var media []byte
	end := 0.0
	for _, line := range strings.Split(string(list), "\n") {
		if d, ok := strings.CutPrefix(line, "#EXTINF:"); ok {
			secs, _ := strconv.ParseFloat(strings.TrimSuffix(d, ","), 64)
			end += secs
		}
	}
	names := []string{"init.mp4"}
	for i := range strings.Count(string(list), "#EXTINF:") {
		names = append(names, "s"+strconv.Itoa(i)+".m4s")
	}
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(s.dir, n))
		if err != nil {
			t.Fatal(err)
		}
		media = append(media, b...)
	}
	joined := filepath.Join(t.TempDir(), "joined.mp4")
	if err := os.WriteFile(joined, media, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err = exec.Command("ffprobe", "-v", "error", "-select_streams", "v", "-show_entries",
		"packet=pts_time,duration_time", "-of", "csv=p=0", joined).Output()
	if err != nil {
		t.Skipf("ffprobe: %v", err)
	}
	last := 0.0
	for _, line := range strings.Fields(string(out)) {
		pts, dur, _ := strings.Cut(strings.TrimSuffix(line, ","), ",")
		a, _ := strconv.ParseFloat(pts, 64)
		b, _ := strconv.ParseFloat(dur, 64)
		last = max(last, a+b)
	}
	if math.Abs(last-end) > 0.3 {
		t.Errorf("playlist ends at %.2f s, the picture at %.2f s", end, last)
	}
}

// ffmpeg only runs a little ahead of what the viewer has asked for.
func TestHLSThrottle(t *testing.T) {
	tc, job := hlsTest(t, Config{HLSAhead: 12 * time.Second})
	s := startHLS(t, tc, job)
	time.Sleep(time.Second)
	_, to, done := s.Available()
	if done || to < 12 || to > 20 {
		t.Fatalf("produced to %.1f s (done %v) before anything was asked for", to, done)
	}
	for i := 0; ; i++ {
		eventually(t, "segment "+strconv.Itoa(i)+" never came", func() bool { return fetch(s, i) == nil })
		if _, end, done := s.Available(); done {
			if end < 119 {
				t.Errorf("ended at %.1f s", end)
			}
			break
		}
	}
	// ffmpeg is done, so its slot is free, but the stream is still being watched.
	eventually(t, "slot not released", func() bool { return len(tc.remux) == 0 })
	if len(tc.Active()) != 1 {
		t.Errorf("Active = %v", tc.Active())
	}
}

// Over the size cap, what the viewer has passed is deleted and production waits.
func TestHLSSizeCap(t *testing.T) {
	tc, job := hlsTest(t, Config{HLSMaxBytes: 1})
	s := startHLS(t, tc, job)
	for i := range 12 {
		eventually(t, "segment "+strconv.Itoa(i)+" never came", func() bool { return fetch(s, i) == nil })
		// Counted by name: a directory read during writes may repeat one.
		files, _ := filepath.Glob(filepath.Join(s.dir, "s*.m4s"))
		slices.Sort(files)
		if n := len(slices.Compact(files)); n > keepBehind+startupSegments+2 {
			t.Fatalf("%d segments on disk at segment %d", n, i)
		}
	}
	if from, _, _ := s.Available(); from == 0 || fetch(s, 0) == nil {
		t.Errorf("old segments were kept (from %.1f)", from)
	}
	tc.Stop("u:a")
	tc.hls.mu.Lock()
	defer tc.hls.mu.Unlock()
	if tc.hls.bytes != 0 {
		t.Errorf("bytes = %d after stopping", tc.hls.bytes)
	}
}

func TestHLSIdleAndStartupCleanup(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, strings.Repeat("ab", 16))
	keep := filepath.Join(dir, "not-ours")
	for _, d := range []string{stale, keep} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	tc, job := hlsTest(t, Config{HLSDir: dir, HLSIdle: 500 * time.Millisecond})
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("segments of a previous run were not removed")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Error("removed something that is not ours")
	}
	s := startHLS(t, tc, job)
	eventually(t, "idle stream not ended", func() bool {
		_, err := os.Stat(s.dir)
		return os.IsNotExist(err) && len(tc.Active()) == 0 && len(tc.remux) == 0
	})
}

// A progressive stream of the same playback session replaces the HLS one.
func TestHLSReplacedByRun(t *testing.T) {
	tc, job := hlsTest(t, Config{MaxTranscodes: 1})
	s := startHLS(t, tc, job)
	if tc.HasCapacity(MethodRemux, "u:b") || !tc.HasCapacity(MethodRemux, "u:a") {
		t.Error("the stream should hold the only slot, for its own session")
	}
	if _, err := tc.StartHLS("q", "f", Job{Source: job.Source, Decision: job.Decision,
		Session: SessionInfo{Session: "u:b"}, Path: job.Path}); err != nil {
		t.Fatal(err)
	} else if b := tc.HLSByKey("u:b"); b != nil {
		if _, err := b.Playlist(context.Background(), ""); err != ErrBusy {
			t.Errorf("second stream = %v, want busy", err)
		}
	}
	var out countingWriter
	job.Start = 118
	if err := tc.Run(context.Background(), job, &out); err != nil || out == 0 {
		t.Fatalf("Run = %d bytes, %v", out, err)
	}
	if _, err := os.Stat(s.dir); !os.IsNotExist(err) {
		t.Error("HLS segments left behind")
	}
}
