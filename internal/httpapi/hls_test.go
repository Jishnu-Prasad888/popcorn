package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jishnu-Prasad888/popcorn/internal/authz"
	"github.com/Jishnu-Prasad888/popcorn/internal/catalog"
	"github.com/Jishnu-Prasad888/popcorn/internal/librarydb"
	"github.com/Jishnu-Prasad888/popcorn/internal/probe"
	"github.com/Jishnu-Prasad888/popcorn/internal/stream"
)

var extinf = regexp.MustCompile(`#EXTINF:([0-9.]+),\n(hls/[0-9a-f]{32}/s[0-9]+\.m4s)`)

// TestHLSPlayback plays a real file through the playlist and its segments,
// seeks, and checks who may fetch them.
func TestHLSPlayback(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil || !probe.Available() {
		t.Skip("ffmpeg and ffprobe are not installed")
	}
	hlsDir := t.TempDir()
	transcoder := stream.NewTranscoder(stream.Config{HLSDir: hlsDir},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(transcoder.StopAll)
	_, admin, viewer, libID := newAuthzTestServerWith(t, func(d *Dependencies) { d.Transcoder = transcoder })

	root := libraryRoot(t, admin, libID)
	rel := "Movies/Heat (1995)/Heat (1995).mkv"
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	const length = 30.0
	out, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=s=320x240:r=24:d=30", "-f", "lavfi", "-i", "sine=d=30",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-g", "48", "-c:a", "aac", full).CombinedOutput()
	if err != nil {
		t.Skipf("cannot make a test clip: %v: %s", err, out)
	}
	if err := seedLibraryFile(t, root, "clip", rel, 1); err != nil {
		t.Fatal(err)
	}
	ldb, release, err := librarydb.Acquire(filepath.Join(root, ".popcorn"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	res, err := probe.File(context.Background(), full)
	if err != nil {
		t.Fatal(err)
	}
	if err := catalog.SaveProbe(context.Background(), ldb, "clip", 1, "x", res, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.Sync(context.Background(), ldb, catalog.KindMixed); err != nil {
		t.Fatal(err)
	}
	vid := viewerID(t, admin)
	grantCap(t, admin, libID, vid, authz.LibraryKey(libID), []string{"read"})

	base := "/api/v1/libraries/" + libID + "/files/clip/"
	rec := admin.do(t, http.MethodGet, base+"decide?vc=h264&ac=aac&ct=mp4", nil)
	var decided struct {
		HLS string `json:"hls_url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &decided); err != nil || !strings.HasPrefix(decided.HLS, base+"hls.m3u8?") {
		t.Fatalf("decide = %s (%v)", rec.Body.String(), err)
	}

	// play follows the playlist to its end as a player would, and returns the
	// listed duration, the segment URLs and the decoded duration.
	play := func(list string) (listed float64, segments []string, decoded float64) {
		t.Helper()
		var body string
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			rec := admin.do(t, http.MethodGet, list, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d %s", list, rec.Code, rec.Body.String())
			}
			body = rec.Body.String()
			// Ask for the latest segment so that production goes on.
			if m := extinf.FindAllStringSubmatch(body, -1); len(m) > 0 {
				admin.do(t, http.MethodGet, base+m[len(m)-1][2], nil)
			}
			if strings.Contains(body, "#EXT-X-ENDLIST") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("playlist never ended:\n%s", body)
			}
		}
		init := regexp.MustCompile(`#EXT-X-MAP:URI="([^"]+)"`).FindStringSubmatch(body)
		if init == nil {
			t.Fatalf("no init segment:\n%s", body)
		}
		var media []byte
		fetch := func(name string) {
			rec := admin.do(t, http.MethodGet, base+name, nil)
			if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
				t.Fatalf("GET %s = %d", name, rec.Code)
			}
			media = append(media, rec.Body.Bytes()...)
		}
		fetch(init[1])
		for _, m := range extinf.FindAllStringSubmatch(body, -1) {
			d, _ := strconv.ParseFloat(m[1], 64)
			listed += d
			segments = append(segments, base+m[2])
			fetch(m[2])
		}
		joined := filepath.Join(t.TempDir(), "joined.mp4")
		if err := os.WriteFile(joined, media, 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(ffmpeg, "-v", "error", "-i", joined, "-f", "null", "-").CombinedOutput(); err != nil || len(out) > 0 {
			t.Fatalf("segments do not decode: %v %s", err, out)
		}
		got, err := probe.File(context.Background(), joined)
		if err != nil {
			t.Fatal(err)
		}
		return listed, segments, got.Duration
	}
	near := func(what string, got, want float64) {
		t.Helper()
		if math.Abs(got-want) > 0.6 {
			t.Errorf("%s = %.2f, want about %.2f", what, got, want)
		}
	}

	var last string
	for i, method := range []string{"remux", "transcode"} {
		list := decided.HLS
		u, err := url.Parse(list)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		q.Set("method", method)
		list = u.Path + "?" + q.Encode() + "&session=abc&n=" + strconv.Itoa(i)

		listed, first, decoded := play(list + "&start=0")
		near(method+" listed", listed, length)
		near(method+" decoded", decoded, length)
		if len(first) < 3 {
			t.Errorf("%s: %d segments", method, len(first))
		}

		// Seek: the same session starts again further on.
		listed, segments, _ := play(list + "&start=20")
		near(method+" listed after seek", listed, length-20)
		if code := admin.do(t, http.MethodGet, first[0], nil).Code; code != http.StatusNotFound {
			t.Errorf("segment of the replaced stream = %d", code)
		}
		if code := admin.do(t, http.MethodGet, list+"&start=0", nil).Code; code != http.StatusNotFound {
			t.Errorf("late reload of the replaced playlist = %d", code)
		}
		last = segments[0]
	}

	status := base + "hls-status?session=abc"
	rec = admin.do(t, http.MethodGet, status, nil)
	var span struct {
		From, To float64
		Done     bool
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &span); err != nil || rec.Code != http.StatusOK || span.From != 0 || !span.Done {
		t.Errorf("status = %d %s", rec.Code, rec.Body.String())
	}
	if len(transcoder.Active()) != 1 {
		t.Errorf("active streams = %v", transcoder.Active())
	}

	dir := last[:strings.LastIndex(last, "/")+1]
	for _, name := range []string{"..%2F..%2Ftest.db", "%2e%2e%2finit.mp4", "s-1.m4s", "s00.m4s", "s99.m4s", "init.mp4.part"} {
		if code := admin.do(t, http.MethodGet, dir+name, nil).Code; code == http.StatusOK {
			t.Errorf("GET %s = 200", name)
		}
	}
	// Someone else who may read the file still may not read this stream.
	for _, u := range []string{last, dir + "init.mp4", status} {
		if code := viewer.do(t, http.MethodGet, u, nil).Code; code != http.StatusNotFound {
			t.Errorf("another user's GET %s = %d", u, code)
		}
	}
	// A deny placed while watching closes the playlist and every segment.
	own := decided.HLS + "&session=v&start=0"
	rec = viewer.do(t, http.MethodGet, own, nil)
	m := extinf.FindStringSubmatch(rec.Body.String())
	if rec.Code != http.StatusOK || m == nil {
		t.Fatalf("viewer playlist = %d %s", rec.Code, rec.Body.String())
	}
	denyCap(t, admin, libID, vid, authz.FileKey(libID, rel), []string{"read"})
	for _, u := range []string{own, base + m[2], base + "hls-status?session=v"} {
		if code := viewer.do(t, http.MethodGet, u, nil).Code; code != http.StatusForbidden {
			t.Errorf("denied GET %s = %d", u, code)
		}
	}

	for _, s := range []string{"abc"} {
		if rec := admin.do(t, http.MethodPost, "/api/v1/playback/stop", map[string]string{"session": s}); rec.Code != http.StatusNoContent {
			t.Fatalf("stop = %d", rec.Code)
		}
	}
	if code := admin.do(t, http.MethodGet, last, nil).Code; code != http.StatusNotFound {
		t.Errorf("segment after stop = %d", code)
	}
	transcoder.StopAll()
	if left, _ := os.ReadDir(hlsDir); len(left) != 0 {
		t.Errorf("segment directory not empty: %v", left)
	}
}
