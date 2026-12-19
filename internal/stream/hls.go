package stream

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// HLS playback: ffmpeg's fragmented MP4 is cut into segment files as it
// arrives, listed in a growing ("event") playlist. Reading ffmpeg's output is
// what paces it: while it is far enough ahead of the viewer, or the segment
// directory is full, nothing is read and ffmpeg blocks on the pipe.

// ErrNoHLSSession means the session has ended or never existed.
var ErrNoHLSSession = errors.New("this stream has ended")

const (
	segmentSecs      = 4.0 // a segment closes at the first keyframe after this
	firstSegmentSecs = 2.0 // the first is shorter, so playback starts sooner
	startupSegments  = 2   // listed before the first playlist is handed out
	keepBehind       = 2   // segments kept behind the viewer even when full
	tombstoneFor     = 30 * time.Second
	startupTimeout   = 45 * time.Second
)

type hlsState struct {
	// mu guards everything below and the mutable fields of every session.
	mu sync.Mutex
	// changed is closed and replaced whenever something a waiter cares about
	// happens: a segment appears, the viewer moves, a session ends.
	changed chan struct{}
	byID    map[string]*HLSSession
	byKey   map[string]*HLSSession // playback session → its current stream
	// dead holds recently ended streams, so that a playlist reload that was
	// already on its way cannot start one again.
	dead  map[string]time.Time
	bytes int64 // of all segments on disk
}

type segment struct {
	start, dur float64
	size       int64
}

// HLSSession is one HLS stream of one viewer.
type HLSSession struct {
	ID, UserID string
	// Scope is what the stream was made from; requests must name the same.
	Scope string

	t                *Transcoder
	key, fingerprint string
	dir              string
	cancel           context.CancelFunc
	idle             *time.Timer

	// Guarded by t.hls.mu.
	segments []segment
	first    int // segments before this have been deleted to make room
	viewer   int // last segment asked for, -1 before any
	hasInit  bool
	done     bool // ffmpeg has finished
	closed   bool
	err      error
}

func (t *Transcoder) initHLS() {
	t.hls = hlsState{changed: make(chan struct{}), byID: map[string]*HLSSession{},
		byKey: map[string]*HLSSession{}, dead: map[string]time.Time{}}
	if t.cfg.HLSDir == "" {
		return
	}
	if err := os.MkdirAll(t.cfg.HLSDir, 0o700); err != nil {
		t.logger.Warn("HLS is off: cannot create the segment directory", "dir", t.cfg.HLSDir, "error", err)
		t.cfg.HLSDir = ""
		return
	}
	// Segments left by a crash. Only names this server makes are removed: the
	// directory may be one the administrator shares with other things.
	entries, _ := os.ReadDir(t.cfg.HLSDir)
	for _, e := range entries {
		if b, err := hex.DecodeString(e.Name()); err == nil && len(b) == 16 && e.IsDir() {
			_ = os.RemoveAll(filepath.Join(t.cfg.HLSDir, e.Name()))
		}
	}
}

// HLSEnabled reports whether HLS streams can be made.
func (t *Transcoder) HLSEnabled() bool { return t.cfg.HLSDir != "" }

// HLSDecision adapts a decision to HLS. ok is false when the video cannot be
// carried in an HLS stream that players open (VP8, VP9, MPEG-4 copied).
func HLSDecision(src Source, req Request, d Decision) (Decision, bool) {
	v := src.Video()
	if d.Method == MethodDirect || v == nil {
		return d, false
	}
	if d.VideoCopy && v.Codec != "h264" && v.Codec != "hevc" && v.Codec != "av1" {
		return d, false
	}
	if a := src.Audio(req.Audio); a != nil && d.AudioCopy {
		switch a.Codec {
		case "aac", "mp3", "ac3", "eac3", "flac", "alac":
		default:
			d.AudioCopy = false // Apple's HLS players do not take it
		}
	}
	return d, true
}

func hlsDeadKey(key, fingerprint string) string { return key + "\x00" + fingerprint }

// broadcast wakes every waiter. t.hls.mu must be held.
func (t *Transcoder) broadcast() {
	close(t.hls.changed)
	t.hls.changed = make(chan struct{})
}

// FindHLS returns the running stream of a playback session made from this very
// request, so that a player reloading its playlist gets the same one. It
// returns ErrNoHLSSession for a stream that was stopped or replaced a moment
// ago, which must not be started again.
func (t *Transcoder) FindHLS(key, fingerprint string) (*HLSSession, error) {
	t.hls.mu.Lock()
	defer t.hls.mu.Unlock()
	if s := t.hls.byKey[key]; s != nil && s.fingerprint == fingerprint {
		s.idle.Reset(t.cfg.HLSIdle)
		return s, nil
	}
	if until, ok := t.hls.dead[hlsDeadKey(key, fingerprint)]; ok && time.Now().Before(until) {
		return nil, ErrNoHLSSession
	}
	return nil, nil
}

// StartHLS starts an HLS stream for job, replacing whatever the playback
// session named by job.Session.Session was streaming.
func (t *Transcoder) StartHLS(fingerprint, scope string, j Job) (*HLSSession, error) {
	bin := ffmpegBin()
	if bin == "" {
		return nil, ErrNoFFmpeg
	}
	key := j.Session.Session
	if !t.HLSEnabled() || key == "" {
		return nil, ErrNoHLSSession
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, err
	}
	id := hex.EncodeToString(raw[:])
	ctx, cancel := context.WithCancel(context.Background())
	s := &HLSSession{ID: id, UserID: j.Session.UserID, Scope: scope, t: t, key: key,
		fingerprint: fingerprint, dir: filepath.Join(t.cfg.HLSDir, id), cancel: cancel, viewer: -1}

	t.hls.mu.Lock()
	if cur := t.hls.byKey[key]; cur != nil && cur.fingerprint == fingerprint {
		t.hls.mu.Unlock()
		cancel()
		return cur, nil // a concurrent request for the same playlist won
	}
	if err := os.Mkdir(s.dir, 0o700); err != nil {
		t.hls.mu.Unlock()
		cancel()
		return nil, err
	}
	t.hls.byID[id], t.hls.byKey[key] = s, s
	s.idle = time.AfterFunc(t.cfg.HLSIdle, s.Close)
	t.hls.mu.Unlock()

	j.HLS = true
	j.Session.StartedAt = time.Now()
	j.Session.Method = j.Decision.Method
	slots := t.slotsFor(j.Decision.Method)
	r := &running{cancel: s.Close, slots: slots, info: j.Session, hlsID: id}
	t.mu.Lock()
	old := t.sessions[key]
	t.sessions[key] = r
	t.mu.Unlock()
	if old != nil {
		old.cancel()
	}
	go s.produce(ctx, bin, j, r)
	return s, nil
}

// Close ends the stream and deletes its segments.
func (s *HLSSession) Close() {
	t := s.t
	t.hls.mu.Lock()
	if s.closed {
		t.hls.mu.Unlock()
		return
	}
	s.closed = true
	s.idle.Stop()
	delete(t.hls.byID, s.ID)
	if t.hls.byKey[s.key] == s {
		delete(t.hls.byKey, s.key)
	}
	now := time.Now()
	for k, until := range t.hls.dead {
		if now.After(until) {
			delete(t.hls.dead, k)
		}
	}
	t.hls.dead[hlsDeadKey(s.key, s.fingerprint)] = now.Add(tombstoneFor)
	for _, g := range s.segments[s.first:] {
		t.hls.bytes -= g.size
	}
	s.cancel()
	t.broadcast()
	t.hls.mu.Unlock()
	_ = os.RemoveAll(s.dir)

	t.mu.Lock()
	// The entry's cancel is this method; only remove our own.
	if r := t.sessions[s.key]; r != nil && r.hlsID == s.ID {
		delete(t.sessions, s.key)
	}
	t.mu.Unlock()
}

// produce runs ffmpeg and cuts its output into segments.
func (s *HLSSession) produce(ctx context.Context, bin string, j Job, r *running) {
	t := s.t
	err := s.run(ctx, bin, j, r)
	t.hls.mu.Lock()
	s.done = true
	if ctx.Err() == nil {
		s.err = err
	}
	empty := len(s.segments) == 0
	closed := s.closed
	t.broadcast()
	t.hls.mu.Unlock()
	if closed {
		_ = os.RemoveAll(s.dir) // in case a file was made while it was being removed
	}
	if empty && err != nil {
		// Nothing to serve. Leave it a moment for the waiting request to
		// read the error.
		time.AfterFunc(time.Second, s.Close)
	}
}

func (s *HLSSession) run(ctx context.Context, bin string, j Job, r *running) error {
	t := s.t
	select {
	case r.slots <- struct{}{}:
	case <-time.After(3 * time.Second):
		return ErrBusy
	case <-ctx.Done():
		return nil
	}
	defer func() {
		t.mu.Lock()
		r.holds = false
		t.mu.Unlock()
		<-r.slots
	}()
	t.mu.Lock()
	r.active, r.holds = true, true
	t.mu.Unlock()

	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	args := t.Args(j)
	cmd := exec.CommandContext(ctx, bin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &limitedBuffer{buf: &stderr, max: 8 << 10}
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	cutErr := s.cut(ctx, bufio.NewReaderSize(out, 64<<10))
	if cutErr != nil {
		cancel()
	}
	err = cmd.Wait()
	if cutErr != nil {
		err = cutErr
	}
	if err == nil || parent.Err() != nil {
		return nil // finished, or the viewer stopped or moved on
	}
	t.logger.Warn("HLS stream failed", "error", err, "stderr", strings.TrimSpace(stderr.String()),
		"args", strings.Join(args, " "))
	return fmt.Errorf("ffmpeg: %w", err)
}

// cut reads fragmented MP4 and writes init.mp4 and s<N>.m4s.
func (s *HLSSession) cut(ctx context.Context, r io.Reader) error {
	var init bytes.Buffer
	var track mp4Track
	var out *os.File
	var size int64
	var start, end uint64 // of the open segment, in track units
	defer func() {
		if out != nil {
			_ = out.Close()
		}
	}()
	// finish closes the open segment, which lasts until "until".
	finish := func(until uint64) error {
		if out == nil {
			return nil
		}
		name := out.Name()
		err := out.Close()
		out = nil
		if err != nil {
			return err
		}
		s.t.hls.mu.Lock()
		defer s.t.hls.mu.Unlock()
		if s.closed {
			return nil
		}
		if err := os.Rename(name, strings.TrimSuffix(name, ".part")); err != nil {
			return err
		}
		scale := float64(track.timescale)
		g := segment{dur: float64(until-start) / scale, size: size}
		if n := len(s.segments); n > 0 {
			g.start = s.segments[n-1].start + s.segments[n-1].dur
		} else {
			// The playlist counts from the start of the stream, which is
			// before the picture when audio leads it. Players place segments
			// by these durations and drop what falls outside.
			g.dur = float64(until)/scale + track.delay
		}
		s.segments = append(s.segments, g)
		s.t.hls.bytes += size
		s.t.broadcast()
		return nil
	}
	write := func(header []byte, body int64) error {
		if _, err := out.Write(header); err != nil {
			return err
		}
		n, err := io.CopyN(out, r, body)
		size += int64(len(header)) + n
		return err
	}
	number := 0
	for {
		typ, header, body, err := boxHeader(r)
		if errors.Is(err, io.EOF) {
			return finish(end)
		}
		if err != nil {
			return err
		}
		switch typ {
		case "ftyp", "moov", "moof":
			if body > maxHeaderBox {
				return errBadMP4
			}
			data := make([]byte, body)
			if _, err := io.ReadFull(r, data); err != nil {
				return err
			}
			if typ != "moof" {
				init.Write(header)
				init.Write(data)
				if typ == "moov" {
					if track, err = timedTrack(data); err != nil {
						return err
					}
					if err := writeFileAtomic(filepath.Join(s.dir, "init.mp4"), init.Bytes()); err != nil {
						return err
					}
					s.t.hls.mu.Lock()
					s.hasInit = true
					s.t.hls.mu.Unlock()
				}
				continue
			}
			if track.timescale == 0 {
				return errBadMP4
			}
			from, to, ok := fragmentTimes(data, track)
			if ok && out != nil {
				target := segmentSecs
				if number == 1 {
					target = firstSegmentSecs
				}
				if float64(from-start)/float64(track.timescale) >= target {
					if err := finish(from); err != nil {
						return err
					}
				}
			}
			if out == nil {
				if !s.waitForRoom(ctx) {
					return ctx.Err()
				}
				out, err = os.Create(filepath.Join(s.dir, "s"+strconv.Itoa(number)+".m4s.part"))
				if err != nil {
					return err
				}
				number++
				size, start, end = 0, from, from
			}
			end = max(end, to)
			if _, err := out.Write(header); err != nil {
				return err
			}
			if _, err := out.Write(data); err != nil {
				return err
			}
			size += int64(len(header) + len(data))
		case "mdat":
			if out == nil {
				return errBadMP4
			}
			if err := write(header, body); err != nil {
				return err
			}
		default: // mfra and other boxes a player does not need
			if _, err := io.CopyN(io.Discard, r, body); err != nil {
				return err
			}
		}
	}
}

// waitForRoom blocks until another segment may be produced: ffmpeg is not far
// enough ahead of the viewer and the segments fit on disk. It reports false if
// the stream ended meanwhile.
func (s *HLSSession) waitForRoom(ctx context.Context) bool {
	t := s.t
	for {
		t.hls.mu.Lock()
		ahead := 0.0
		n := len(s.segments)
		if n > 0 {
			last := s.segments[n-1]
			ahead = last.start + last.dur
			if s.viewer >= 0 && s.viewer < n {
				ahead -= s.segments[s.viewer].start + s.segments[s.viewer].dur
			}
		}
		full := t.makeRoom()
		// However full the disk, the viewer always gets the next segments.
		starving := n-1-s.viewer < startupSegments
		ok := starving || (ahead < t.cfg.HLSAhead.Seconds() && !full)
		changed := t.hls.changed
		t.hls.mu.Unlock()
		if ok {
			return ctx.Err() == nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return false
		}
	}
}

// makeRoom deletes segments viewers have passed until the total is under the
// cap, and reports whether it is still over. t.hls.mu must be held.
func (t *Transcoder) makeRoom() bool {
	for _, s := range t.hls.byID {
		for t.hls.bytes >= t.cfg.HLSMaxBytes && s.first < s.viewer-keepBehind {
			_ = os.Remove(filepath.Join(s.dir, "s"+strconv.Itoa(s.first)+".m4s"))
			t.hls.bytes -= s.segments[s.first].size
			s.first++
		}
	}
	return t.hls.bytes >= t.cfg.HLSMaxBytes
}

// HLSByID returns a running stream and keeps it from idling out.
func (t *Transcoder) HLSByID(id string) *HLSSession {
	t.hls.mu.Lock()
	defer t.hls.mu.Unlock()
	s := t.hls.byID[id]
	if s != nil {
		s.idle.Reset(t.cfg.HLSIdle)
	}
	return s
}

// HLSByKey returns the stream of a playback session, if it has one.
func (t *Transcoder) HLSByKey(key string) *HLSSession {
	t.hls.mu.Lock()
	defer t.hls.mu.Unlock()
	s := t.hls.byKey[key]
	if s != nil {
		s.idle.Reset(t.cfg.HLSIdle)
	}
	return s
}

// Playlist waits for the stream to have something to play, then lists it.
// Segment URIs start with prefix.
func (s *HLSSession) Playlist(ctx context.Context, prefix string) ([]byte, error) {
	t := s.t
	timeout := time.NewTimer(startupTimeout)
	defer timeout.Stop()
	for {
		t.hls.mu.Lock()
		switch {
		case s.closed:
			t.hls.mu.Unlock()
			return nil, ErrNoHLSSession
		case s.done && len(s.segments) == 0:
			err := s.err
			t.hls.mu.Unlock()
			if err == nil {
				err = ErrNoHLSSession
			}
			return nil, err
		case s.hasInit && (s.done || len(s.segments) >= startupSegments):
			b := s.render(prefix)
			s.idle.Reset(t.cfg.HLSIdle)
			t.hls.mu.Unlock()
			return b, nil
		}
		changed := t.hls.changed
		t.hls.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timeout.C:
			return nil, errors.New("ffmpeg produced nothing in time")
		}
	}
}

// render writes the playlist. t.hls.mu must be held.
func (s *HLSSession) render(prefix string) []byte {
	longest := segmentSecs
	for _, g := range s.segments {
		longest = max(longest, g.dur)
	}
	var b bytes.Buffer
	// EXT-X-START: players otherwise join a growing playlist at its end.
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n"+
		"#EXT-X-PLAYLIST-TYPE:EVENT\n#EXT-X-INDEPENDENT-SEGMENTS\n#EXT-X-START:TIME-OFFSET=0,PRECISE=YES\n"+
		"#EXT-X-MAP:URI=\"%sinit.mp4\"\n", int(math.Ceil(longest)), prefix)
	for i, g := range s.segments {
		fmt.Fprintf(&b, "#EXTINF:%.6f,\n%ss%d.m4s\n", g.dur, prefix, i)
	}
	if s.done {
		b.WriteString("#EXT-X-ENDLIST\n")
	}
	return b.Bytes()
}

// Open returns init.mp4 or a segment file named as in the playlist. The name is
// never used as a path: the file is chosen by the number parsed from it.
func (s *HLSSession) Open(name string) (*os.File, error) {
	t := s.t
	t.hls.mu.Lock()
	defer t.hls.mu.Unlock()
	if s.closed {
		return nil, ErrNoHLSSession
	}
	if name == "init.mp4" && s.hasInit {
		return os.Open(filepath.Join(s.dir, "init.mp4"))
	}
	num, ok := strings.CutPrefix(name, "s")
	num, ok2 := strings.CutSuffix(num, ".m4s")
	i, err := strconv.Atoi(num)
	if !ok || !ok2 || err != nil || strconv.Itoa(i) != num || i < s.first || i >= len(s.segments) {
		return nil, ErrNoHLSSession
	}
	f, err := os.Open(filepath.Join(s.dir, "s"+strconv.Itoa(i)+".m4s"))
	if err == nil && s.viewer != i {
		s.viewer = i
		t.broadcast()
	}
	return f, err
}

// Available is the span of the stream, in its own seconds, that can still be
// fetched.
func (s *HLSSession) Available() (from, to float64, done bool) {
	s.t.hls.mu.Lock()
	defer s.t.hls.mu.Unlock()
	if n := len(s.segments); n > s.first {
		from, to = s.segments[s.first].start, s.segments[n-1].start+s.segments[n-1].dur
	}
	return from, to, s.done
}
