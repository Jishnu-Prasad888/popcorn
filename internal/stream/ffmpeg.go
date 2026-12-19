package stream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrNoFFmpeg means ffmpeg is not installed.
var ErrNoFFmpeg = errors.New("ffmpeg is not installed")

// ErrBusy means every transcode slot is in use.
var ErrBusy = errors.New("the server is already transcoding as many streams as it allows")

var ffmpegBin = sync.OnceValue(func() string {
	p, err := exec.LookPath("ffmpeg")
	if err != nil {
		return ""
	}
	return p
})

// Available reports whether ffmpeg is installed.
func Available() bool { return ffmpegBin() != "" }

// Config tunes transcoding.
type Config struct {
	// MaxTranscodes caps concurrent processes of each kind: remuxes, and
	// transcodes. A Raspberry Pi encoding in software runs one transcode.
	MaxTranscodes int
	// VideoEncoder is the ffmpeg encoder for H.264 output: libx264 (default),
	// h264_nvenc, h264_qsv, h264_vaapi, h264_videotoolbox, h264_v4l2m2m.
	VideoEncoder string
	// Preset is the libx264 speed preset (default veryfast).
	Preset string
	// HWDevice is the VAAPI render node, used with h264_vaapi.
	HWDevice string
	// HLSDir holds HLS segments while they are being watched; "" turns HLS off.
	HLSDir string
	// HLSMaxBytes caps the disk the segments of all sessions use (default 2 GiB).
	HLSMaxBytes int64
	// HLSAhead is how far ffmpeg may run past what the viewer has asked for.
	HLSAhead time.Duration
	// HLSIdle ends a session nothing has been requested from for this long.
	HLSIdle time.Duration
}

// Transcoder runs ffmpeg streams with a bound on concurrency. A new stream
// for the same playback session replaces the old one immediately, so seeking
// never leaves a stale ffmpeg running.
type Transcoder struct {
	cfg    Config
	logger *slog.Logger
	// Copying streams is cheap and encoding is not, so each has its own limit
	// and a paused remux never keeps someone from transcoding.
	remux, encode chan struct{}
	toneMap       bool

	mu       sync.Mutex
	sessions map[string]*running

	hls hlsState
}

type running struct {
	cancel context.CancelFunc
	slots  chan struct{} // the pool it waits for or holds a place in
	active bool          // producing or serving a stream
	holds  bool          // holds a slot
	info   SessionInfo
	hlsID  string // the HLS stream behind this entry, if it is one
}

// SessionInfo describes an active stream, for the dashboard.
type SessionInfo struct {
	Session   string    `json:"session"`
	UserID    string    `json:"user_id"`
	Username  string    `json:"username"`
	Title     string    `json:"title"`
	Method    string    `json:"method"`
	StartedAt time.Time `json:"started_at"`
}

// NewTranscoder returns a Transcoder. A hardware encoder is tried once here;
// if it cannot encode on this machine, libx264 is used instead.
func NewTranscoder(cfg Config, logger *slog.Logger) *Transcoder {
	if cfg.MaxTranscodes <= 0 {
		cfg.MaxTranscodes = 3
	}
	if cfg.VideoEncoder == "" {
		cfg.VideoEncoder = "libx264"
	}
	if cfg.Preset == "" {
		cfg.Preset = "veryfast"
	}
	if cfg.HWDevice == "" {
		cfg.HWDevice = "/dev/dri/renderD128"
	}
	if cfg.VideoEncoder != "libx264" && Available() {
		if err := tryEncoder(cfg); err != nil {
			logger.Warn("video encoder does not work here; using libx264", "encoder", cfg.VideoEncoder, "error", err)
			cfg.VideoEncoder = "libx264"
		}
	}
	if cfg.HLSMaxBytes <= 0 {
		cfg.HLSMaxBytes = 2 << 30
	}
	if cfg.HLSAhead <= 0 {
		cfg.HLSAhead = time.Minute
	}
	if cfg.HLSIdle <= 0 {
		cfg.HLSIdle = 5 * time.Minute
	}
	pi := onRaspberryPi()
	encodes := cfg.MaxTranscodes
	if pi && cfg.VideoEncoder == "libx264" {
		encodes = 1
	}
	t := &Transcoder{cfg: cfg, logger: logger,
		remux: make(chan struct{}, cfg.MaxTranscodes), encode: make(chan struct{}, encodes),
		// Tone mapping in software is far slower than real time on a Pi.
		toneMap:  !pi && canToneMap(),
		sessions: map[string]*running{}}
	t.initHLS()
	return t
}

func onRaspberryPi() bool {
	b, err := os.ReadFile("/proc/device-tree/model")
	return err == nil && bytes.Contains(b, []byte("Raspberry Pi"))
}

// tryEncoder encodes a fraction of a second of black with cfg's encoder.
func tryEncoder(cfg Config) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin"}
	filter := "format=yuv420p"
	if cfg.VideoEncoder == "h264_vaapi" {
		args = append(args, "-vaapi_device", cfg.HWDevice)
		filter = "format=nv12,hwupload"
	}
	args = append(args, "-f", "lavfi", "-i", "color=c=black:s=1280x720:r=25:d=0.2",
		"-vf", filter, "-c:v", cfg.VideoEncoder, "-b:v", "2000k", "-f", "null", "-")
	out, err := exec.CommandContext(ctx, ffmpegBin(), args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %.300s", err, bytes.TrimSpace(out))
	}
	return nil
}

// canToneMap reports whether ffmpeg has the filters that turn HDR into SDR.
func canToneMap() bool {
	if !Available() {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, ffmpegBin(), "-hide_banner", "-filters").Output()
	return err == nil && bytes.Contains(out, []byte(" zscale ")) && bytes.Contains(out, []byte(" tonemap "))
}

// ToneMaps reports whether transcodes of HDR video are converted to SDR.
func (t *Transcoder) ToneMaps() bool { return t.toneMap }

func (t *Transcoder) slotsFor(method string) chan struct{} {
	if method == MethodTranscode {
		return t.encode
	}
	return t.remux
}

// HasCapacity reports whether a stream of this method could start now for
// this playback session. The session's own stream does not count against it,
// since the new one replaces it.
func (t *Transcoder) HasCapacity(method, session string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	slots := t.slotsFor(method)
	used := len(slots)
	if r := t.sessions[session]; r != nil && r.holds && r.slots == slots {
		used--
	}
	return used < cap(slots)
}

// Active lists running streams.
func (t *Transcoder) Active() []SessionInfo {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]SessionInfo, 0, len(t.sessions))
	for _, r := range t.sessions {
		if r.active {
			out = append(out, r.info)
		}
	}
	return out
}

// Stop ends a session's stream, if one is running.
func (t *Transcoder) Stop(session string) {
	t.mu.Lock()
	r := t.sessions[session]
	delete(t.sessions, session)
	t.mu.Unlock()
	if r != nil {
		r.cancel()
	}
}

// StopAll ends every running stream (at shutdown).
func (t *Transcoder) StopAll() {
	t.mu.Lock()
	all := t.sessions
	t.sessions = map[string]*running{}
	t.mu.Unlock()
	for _, r := range all {
		r.cancel()
	}
	t.hls.mu.Lock()
	left := make([]*HLSSession, 0, len(t.hls.byID))
	for _, s := range t.hls.byID {
		left = append(left, s)
	}
	t.hls.mu.Unlock()
	for _, s := range left {
		s.Close()
	}
}

// Job is one stream to produce.
type Job struct {
	Path     string
	Start    float64
	Source   Source
	Request  Request
	Decision Decision
	Session  SessionInfo
	// HLS cuts the output only on keyframes, so every segment can be decoded
	// on its own.
	HLS bool
}

// Args builds the ffmpeg command line for a job. Output is fragmented MP4 on
// stdout, which browsers play progressively from a plain <video> element.
func (t *Transcoder) Args(j Job) []string {
	d := j.Decision
	req := j.Request
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin"}
	vaapi := !d.VideoCopy && t.cfg.VideoEncoder == "h264_vaapi"
	if vaapi {
		args = append(args, "-vaapi_device", t.cfg.HWDevice)
	}
	ss := func() []string {
		if j.Start > 0 {
			return []string{"-ss", strconv.FormatFloat(j.Start, 'f', 3, 64)}
		}
		return nil
	}
	args = append(args, ss()...)
	args = append(args, "-i", j.Path)
	audioInput := 0
	if req.AudioDelay != 0 {
		// A second read of the same file, shifted, supplies the audio.
		args = append(args, "-itsoffset", strconv.FormatFloat(float64(req.AudioDelay)/1000, 'f', 3, 64))
		args = append(args, ss()...)
		args = append(args, "-i", j.Path)
		audioInput = 1
	}

	v := j.Source.Video()
	if v != nil {
		if d.VideoCopy {
			args = append(args, "-map", "0:v:0", "-c:v", "copy")
			if v.Codec == "hevc" {
				args = append(args, "-tag:v", "hvc1")
			}
		} else {
			filters := []string{}
			// Encoding more than 1080p in software (or on the Pi 4's encoder,
			// which cannot) does not keep up with playback.
			software := t.cfg.VideoEncoder == "libx264" || t.cfg.VideoEncoder == "h264_v4l2m2m"
			maxHeight := req.MaxHeight
			if software && (maxHeight == 0 || maxHeight > softwareMaxHeight) {
				maxHeight = softwareMaxHeight
			}
			switch {
			case software && (v.Width > softwareMaxWidth || v.Height > maxHeight):
				filters = append(filters, fmt.Sprintf(
					"scale=w='min(%d,iw)':h='min(%d,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2",
					softwareMaxWidth, maxHeight))
			case !software && maxHeight > 0 && v.Height > maxHeight:
				filters = append(filters, fmt.Sprintf("scale=-2:%d", maxHeight))
			}
			toneMapped := false
			if t.toneMap && j.Source.HDR != "" {
				filters = append(filters, toneMapFilter(j.Source.HDR))
				toneMapped = true
			}
			if v.PixFmt != "yuv420p" && !toneMapped {
				filters = append(filters, "format=yuv420p")
			}
			if vaapi {
				filters = append(filters, "format=nv12", "hwupload")
			}
			if req.BurnSub >= 0 || len(filters) > 0 {
				head := "[0:v:0]"
				if req.BurnSub >= 0 {
					head = fmt.Sprintf("[0:v:0][0:s:%d]overlay=eof_action=pass", req.BurnSub)
					if len(filters) > 0 {
						head += ","
					}
				}
				args = append(args, "-filter_complex", head+strings.Join(filters, ",")+"[vout]", "-map", "[vout]")
			} else {
				args = append(args, "-map", "0:v:0")
			}
			args = append(args, "-c:v", t.cfg.VideoEncoder)
			switch t.cfg.VideoEncoder {
			case "libx264":
				// No -level: libx264 picks the one the picture needs.
				args = append(args, "-preset", t.cfg.Preset, "-profile:v", "high", "-crf", "21")
			case "h264_nvenc":
				args = append(args, "-preset", "p4", "-profile:v", "high")
			}
			rate := req.MaxBitrate
			if rate == 0 {
				rate = defaultBitrate(maxHeight, v.Height)
			}
			if t.cfg.VideoEncoder == "h264_v4l2m2m" {
				// It ignores -maxrate and otherwise encodes at 200 kb/s.
				args = append(args, "-b:v", strconv.Itoa(rate)+"k")
			}
			args = append(args, "-maxrate", strconv.Itoa(rate)+"k", "-bufsize", strconv.Itoa(rate*2)+"k",
				"-g", "48", "-keyint_min", "48", "-sc_threshold", "0")
		}
	}
	if a := j.Source.Audio(req.Audio); a != nil {
		args = append(args, "-map", fmt.Sprintf("%d:a:%d", audioInput, req.Audio))
		// Copied audio cannot be cut where the picture is: after a seek it
		// would start at the source's previous keyframe while the re-encoded
		// picture starts exactly, so it is encoded too.
		if d.AudioCopy && (d.VideoCopy || j.Start == 0) {
			args = append(args, "-c:a", "copy")
			if a.Codec == "aac" {
				// AAC from MPEG-TS is framed in a way MP4 does not take.
				args = append(args, "-bsf:a", "aac_adtstoasc")
			}
		} else {
			// 5.1 stays 5.1, and anything larger (7.1) is mixed down to it.
			ch := 2
			if a.Channels >= 6 {
				ch = 6
			}
			args = append(args, "-c:a", "aac", "-ac", strconv.Itoa(ch), "-b:a", strconv.Itoa(64*ch+64)+"k")
		}
	}
	movflags := []string{"-movflags", "frag_keyframe+empty_moov+default_base_moof", "-frag_duration", "2000000"}
	if j.HLS {
		// delay_moov describes the audio properly: without it Chromium's HLS
		// player rejects AAC.
		movflags = []string{"-movflags", "frag_keyframe+empty_moov+default_base_moof+delay_moov"}
	}
	args = append(args,
		"-sn", "-dn",
		"-map_metadata", "-1", "-map_chapters", "-1",
		"-avoid_negative_ts", "make_zero",
		"-max_muxing_queue_size", "2048")
	args = append(append(args, movflags...), "-f", "mp4", "pipe:1")
	return args
}

const (
	softwareMaxWidth  = 1920
	softwareMaxHeight = 1080
)

// toneMapFilter turns HDR (HDR10 or HLG) into SDR BT.709.
func toneMapFilter(hdr string) string {
	transfer := "smpte2084"
	if hdr == "HLG" {
		transfer = "arib-std-b67"
	}
	// setparams fills in what a file that only names its transfer leaves out;
	// without primaries and a matrix zscale refuses to convert.
	return "setparams=color_primaries=bt2020:color_trc=" + transfer + ":colorspace=bt2020nc," +
		"zscale=t=linear:npl=100,format=gbrpf32le,zscale=p=bt709," +
		"tonemap=tonemap=hable:desat=0,zscale=t=bt709:m=bt709:r=tv,format=yuv420p"
}

func defaultBitrate(maxHeight, srcHeight int) int {
	h := srcHeight
	if maxHeight > 0 && maxHeight < h {
		h = maxHeight
	}
	switch {
	case h >= 2000:
		return 20000
	case h >= 1000:
		return 8000
	case h >= 700:
		return 4000
	case h >= 470:
		return 2000
	default:
		return 1000
	}
}

// Run streams a job to w until it finishes, the context ends, or the session
// is replaced. When the stream is ended early and w has an Interrupt method,
// it is called to unblock a write a paused viewer is not reading.
func (t *Transcoder) Run(ctx context.Context, j Job, w io.Writer) error {
	bin := ffmpegBin()
	if bin == "" {
		return ErrNoFFmpeg
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	slots := t.slotsFor(j.Decision.Method)
	var r *running
	if id := j.Session.Session; id != "" {
		j.Session.StartedAt = time.Now()
		j.Session.Method = j.Decision.Method
		// Registered before waiting for a slot, so that a newer request for
		// this session cancels this one even while it waits.
		r = &running{cancel: cancel, slots: slots, info: j.Session}
		t.mu.Lock()
		old := t.sessions[id]
		t.sessions[id] = r
		t.mu.Unlock()
		if old != nil {
			old.cancel()
		}
		defer func() {
			t.mu.Lock()
			if t.sessions[id] == r {
				delete(t.sessions, id)
			}
			t.mu.Unlock()
		}()
	}
	select {
	case slots <- struct{}{}:
	case <-time.After(3 * time.Second):
		return ErrBusy
	case <-ctx.Done():
		return nil
	}
	defer func() { <-slots }()
	if r != nil {
		t.mu.Lock()
		r.active, r.holds = true, true
		t.mu.Unlock()
	}
	if i, ok := w.(interface{ Interrupt() }); ok {
		done := make(chan struct{})
		stop := context.AfterFunc(ctx, func() {
			defer close(done)
			i.Interrupt()
		})
		// Runs before cancel(): a stream that finished is not interrupted.
		defer func() {
			if !stop() {
				<-done
			}
		}()
	}

	args := t.Args(j)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdout = w
	var stderr bytes.Buffer
	cmd.Stderr = &limitedBuffer{buf: &stderr, max: 8 << 10}
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil // the viewer seeked, stopped, or closed the page
	}
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		t.logger.Warn("ffmpeg stream failed", "error", err, "stderr", msg, "args", strings.Join(args, " "))
		return fmt.Errorf("ffmpeg: %v", err)
	}
	return nil
}

type limitedBuffer struct {
	buf *bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.max - l.buf.Len(); room > 0 {
		if len(p) > room {
			l.buf.Write(p[:room])
		} else {
			l.buf.Write(p)
		}
	}
	return len(p), nil
}

// SubtitleToVTT converts a subtitle (an embedded track, typeIndex >= 0, or an
// external file, typeIndex < 0) to WebVTT, caching the result at cachePath.
// language (ISO 639-2, "" if unknown) picks the character set of a file that
// is not UTF-8. Requests for the same cachePath share one conversion, which
// finishes even if the request that started it goes away.
func SubtitleToVTT(ctx context.Context, path string, typeIndex int, language, cachePath string) ([]byte, error) {
	if b, err := os.ReadFile(cachePath); err == nil && len(b) > 0 {
		return b, nil
	}
	bin := ffmpegBin()
	if bin == "" {
		return nil, ErrNoFFmpeg
	}
	c := &conversion{done: make(chan struct{})}
	if v, running := conversions.LoadOrStore(cachePath, c); running {
		c = v.(*conversion)
	} else {
		go func() {
			defer close(c.done)
			defer conversions.Delete(cachePath)
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
			defer cancel()
			// Another conversion may have finished since the read above.
			if b, err := os.ReadFile(cachePath); err == nil && len(b) > 0 {
				c.data = b
				return
			}
			c.data, c.err = convertSubtitle(ctx, bin, path, typeIndex, language)
			if c.err == nil {
				if err := writeFileAtomic(cachePath, c.data); err != nil {
					slog.Warn("cache subtitle", "path", cachePath, "error", err)
				}
			}
		}()
	}
	select {
	case <-c.done:
		return c.data, c.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type conversion struct {
	done chan struct{}
	data []byte
	err  error
}

var conversions sync.Map // cache path → *conversion

// writeFileAtomic writes data so that a reader sees all of it or none.
func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "*.part")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }() // fails once renamed
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Chmod(f.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func convertSubtitle(ctx context.Context, bin, path string, typeIndex int, language string) ([]byte, error) {
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin"}
	if typeIndex < 0 && strings.EqualFold(filepath.Ext(path), ".sub") {
		// MicroDVD .sub files carry frame numbers; assume film rate.
		args = append(args, "-sub_charenc", "UTF-8")
	}
	args = append(args, "-i", path)
	if typeIndex >= 0 {
		args = append(args, "-map", fmt.Sprintf("0:s:%d", typeIndex))
	}
	args = append(args, "-c:s", "webvtt", "-f", "webvtt", "pipe:1")
	cmd := exec.CommandContext(ctx, bin, args...)
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &limitedBuffer{buf: &stderr, max: 4 << 10}
	if err := cmd.Run(); err != nil {
		// Files that are not UTF-8: try the language's legacy character set.
		if typeIndex < 0 && strings.Contains(stderr.String(), "Invalid UTF-8") {
			return convertLegacy(ctx, bin, path, language)
		}
		return nil, fmt.Errorf("convert subtitle: %s", strings.TrimSpace(stderr.String()))
	}
	return out.Bytes(), nil
}

// legacyEncodings is the character set that subtitle files of a language were
// written in before UTF-8. Languages not listed use Western European.
var legacyEncodings = map[string]string{
	"rus": "CP1251", "ukr": "CP1251", "bul": "CP1251", "srp": "CP1251", "mac": "CP1251", "bel": "CP1251",
	"ara": "CP1256", "per": "CP1256", "urd": "CP1256",
	"pol": "CP1250", "cze": "CP1250", "slo": "CP1250", "hun": "CP1250", "rum": "CP1250", "hrv": "CP1250",
	"slv": "CP1250", "gre": "CP1253", "tur": "CP1254", "heb": "CP1255", "est": "CP1257", "lav": "CP1257",
	"lit": "CP1257", "vie": "CP1258", "tha": "CP874", "chi": "GB18030", "jpn": "CP932", "kor": "CP949",
}

func convertLegacy(ctx context.Context, bin, path, language string) ([]byte, error) {
	encodings := []string{"CP1252", "ISO-8859-1"}
	if enc := legacyEncodings[language]; enc != "" {
		encodings = append([]string{enc}, encodings...)
	}
	for _, enc := range encodings {
		cmd := exec.CommandContext(ctx, bin, "-hide_banner", "-loglevel", "error", "-nostdin",
			"-sub_charenc", enc, "-i", path, "-c:s", "webvtt", "-f", "webvtt", "pipe:1")
		out, err := cmd.Output()
		if err == nil && len(out) > 0 {
			return out, nil
		}
	}
	return nil, errors.New("convert subtitle: unsupported text encoding")
}

// Frame writes a JPEG still of the video at position secs to dest, scaled to
// width pixels wide.
func Frame(ctx context.Context, path string, secs float64, width int, dest string) error {
	bin := ffmpegBin()
	if bin == "" {
		return ErrNoFFmpeg
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp := dest + ".part.jpg"
	// Scale before "thumbnail", which holds its whole batch of frames in
	// memory (40 full 4K frames was over 1 GB); one decoder thread and a low
	// priority leave the machine to playback.
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-filter_threads", "1",
		"-threads", "1", "-ss", strconv.FormatFloat(secs, 'f', 2, 64), "-i", path,
		"-map", "0:v:0", "-frames:v", "1",
		"-vf", fmt.Sprintf("scale=%d:-2,thumbnail=10", width),
		"-q:v", "3", "-y", tmp}
	name := bin
	if nice, err := exec.LookPath("nice"); err == nil {
		name, args = nice, append([]string{"-n", "10", bin}, args...)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &limitedBuffer{buf: &stderr, max: 2 << 10}
	if err := cmd.Run(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("extract frame: %s", strings.TrimSpace(stderr.String()))
	}
	if st, err := os.Stat(tmp); err != nil || st.Size() == 0 {
		_ = os.Remove(tmp)
		return errors.New("extract frame: no output")
	}
	return os.Rename(tmp, dest)
}
