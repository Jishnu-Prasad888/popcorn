package httpapi

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jishnu-Prasad888/popcorn/internal/audit"
	"github.com/Jishnu-Prasad888/popcorn/internal/auth"
	"github.com/Jishnu-Prasad888/popcorn/internal/authz"
	"github.com/Jishnu-Prasad888/popcorn/internal/db"
	"github.com/Jishnu-Prasad888/popcorn/internal/diskspace"
	"github.com/Jishnu-Prasad888/popcorn/internal/metrics"
)

func denyCaps(t *testing.T, admin *testClient, libID, userID, key string, caps []string) {
	t.Helper()
	rec := admin.do(t, http.MethodPost, "/api/v1/libraries/"+libID+"/permissions",
		map[string]any{"user_id": userID, "key": key, "caps": caps, "effect": "deny"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("deny grant = %d, body=%s", rec.Code, rec.Body.String())
	}
}

// A doubled or trailing separator must not produce a permission key that
// slips past a deny on the folder.
func TestDenyHoldsForUncleanPaths(t *testing.T) {
	_, admin, viewer, libID := newAuthzTestServer(t)
	uploadFile(t, admin, libID, "a/b/secret.jpg")
	vid := viewerID(t, admin)
	grantCap(t, admin, libID, vid, authz.LibraryKey(libID),
		[]string{"read", "download", "create", "edit", "move", "delete"})
	denyCaps(t, admin, libID, vid, authz.FolderKey(libID, "a/b"),
		[]string{"read", "download", "create", "edit", "move", "delete"})

	base := "/api/v1/libraries/" + libID
	const dirty = "a//b/secret.jpg"
	cases := []struct {
		name, method, url string
		body              map[string]any
	}{
		{"rename", http.MethodPost, "/files/x/rename", map[string]any{"path": dirty, "new_name": "n.jpg"}},
		{"move", http.MethodPost, "/files/x/move", map[string]any{"path": dirty, "new_path": "out.jpg"}},
		{"move into", http.MethodPost, "/files/x/move", map[string]any{"path": "a/b/secret.jpg", "new_path": "a//b/n.jpg"}},
		{"copy from", http.MethodPost, "/files/x/copy", map[string]any{"path": dirty, "dest_path": "out.jpg"}},
		{"delete", http.MethodDelete, "/files/x", map[string]any{"path": dirty}},
		{"mkdir", http.MethodPost, "/folders", map[string]any{"path": "a//b/new"}},
	}
	for _, c := range cases {
		rec := viewer.do(t, c.method, base+c.url, c.body)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s = %d, want 403 (body=%s)", c.name, rec.Code, rec.Body.String())
		}
	}
	if rec := rawUpload(t, viewer, libID, "a//b/new.jpg"); rec.Code != http.StatusForbidden {
		t.Errorf("upload = %d, want 403", rec.Code)
	}
}

func TestMoveRequiresCreateAtDestination(t *testing.T) {
	_, admin, viewer, libID := newAuthzTestServer(t)
	uploadFile(t, admin, libID, "mine/a.jpg")
	uploadFile(t, admin, libID, "theirs/b.jpg")
	grantCap(t, admin, libID, viewerID(t, admin), authz.FolderKey(libID, "mine"),
		[]string{"read", "move", "create"})

	move := func(to string) int {
		return viewer.do(t, http.MethodPost, "/api/v1/libraries/"+libID+"/files/x/move",
			map[string]any{"path": "mine/a.jpg", "new_path": to}).Code
	}
	if got := move("theirs/a.jpg"); got != http.StatusForbidden {
		t.Fatalf("move into a folder without create = %d, want 403", got)
	}
	if got := move("mine/sub/a.jpg"); got != http.StatusOK {
		t.Fatalf("move within a permitted folder = %d, want 200", got)
	}
}

func TestUploadRejectsFileBeforePath(t *testing.T) {
	_, admin, _, libID := newAuthzTestServer(t)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "a.jpg")
	_, _ = fw.Write([]byte("x"))
	_ = mw.WriteField("path", "a.jpg")
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/libraries/"+libID+"/files/upload", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	for name, value := range admin.cookies {
		req.AddCookie(&http.Cookie{Name: name, Value: value})
	}
	rec := httptest.NewRecorder()
	admin.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "must come before") {
		t.Fatalf("file-first upload = %d %s, want 400", rec.Code, rec.Body.String())
	}
}

func TestUploadAndCopyRefuseAFullDisk(t *testing.T) {
	_, admin, _, libID := newAuthzTestServer(t)
	uploadFile(t, admin, libID, "a.jpg")

	old := diskspace.Usage
	diskspace.Usage = func(string) (uint64, uint64, bool) { return 1 << 20, 100 << 30, true }
	t.Cleanup(func() { diskspace.Usage = old })

	if rec := rawUpload(t, admin, libID, "b.jpg"); rec.Code != http.StatusInsufficientStorage {
		t.Fatalf("upload = %d (%s), want 507", rec.Code, rec.Body.String())
	}
	rec := admin.do(t, http.MethodPost, "/api/v1/libraries/"+libID+"/files/x/copy",
		map[string]any{"path": "a.jpg", "dest_path": "c.jpg"})
	if rec.Code != http.StatusInsufficientStorage {
		t.Fatalf("copy = %d (%s), want 507", rec.Code, rec.Body.String())
	}
}

func TestLoginLimitIgnoresUsernameAndUntrustedForwardedFor(t *testing.T) {
	server := newAuthServer(t)
	// Hold the limiter's clock: on a slow machine each password check takes
	// long enough to earn the next attempt back.
	start := time.Now()
	server.ratelimit.now = func() time.Time { return start }
	client := &testClient{handler: server.Handler()}
	var last int
	for i := range rateLimitCapacity + 3 {
		n := strconv.Itoa(i)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login",
			strings.NewReader(`{"username":"user`+n+`","password":"not-the-password"}`))
		req.Header.Set("X-Forwarded-For", "198.51.100."+n) // spoofed: peer is not a proxy
		rec := httptest.NewRecorder()
		client.handler.ServeHTTP(rec, req)
		last = rec.Code
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429 despite rotating usernames and addresses", last)
	}
}

func TestLoginRejectsOverlongUsername(t *testing.T) {
	_, client := newAuthTestServer(t)
	rec := client.roundTrip(t, http.MethodPost, "/api/v1/auth/login",
		`{"username":"`+strings.Repeat("a", 4096)+`","password":"not-the-password"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
}

func TestClientIP(t *testing.T) {
	proxies := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	cases := []struct {
		trusted         []netip.Prefix
		remote, xff, ip string
	}{
		{nil, "127.0.0.1:1", "203.0.113.5", "203.0.113.5"},
		{nil, "[::1]:1", "203.0.113.5", "203.0.113.5"},
		{nil, "[2001:db8::7]:1", "", "2001:db8::7"},
		{nil, "192.0.2.1:1", "203.0.113.5", "192.0.2.1"},
		{nil, "127.0.0.1:1", "spoof, 203.0.113.5", "203.0.113.5"},
		{nil, "127.0.0.1:1", "garbage", "127.0.0.1"},
		{proxies, "10.0.0.2:1", "1.1.1.1, 203.0.113.5, 10.0.0.3", "203.0.113.5"},
		{proxies, "127.0.0.1:1", "203.0.113.5", "127.0.0.1"},
		{[]netip.Prefix{}, "127.0.0.1:1", "203.0.113.5", "127.0.0.1"},
	}
	for _, c := range cases {
		s := New(Dependencies{Logger: testLogger(), TrustedProxies: c.trusted})
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = c.remote
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if got := s.clientIP(r); got != c.ip {
			t.Errorf("clientIP(%s, %q) = %s, want %s", c.remote, c.xff, got, c.ip)
		}
	}
}

func TestRateLimiterStaysBounded(t *testing.T) {
	rl := newRateLimiter()
	for i := range rateLimitMaxClients * 2 {
		rl.recordFailure(strconv.Itoa(i), "x")
	}
	if len(rl.buckets) > rateLimitMaxClients {
		t.Fatalf("tracked = %d, want at most %d", len(rl.buckets), rateLimitMaxClients)
	}
}

func TestPasswordHashSlotGivesUpWithTheClient(t *testing.T) {
	s := New(Dependencies{Logger: testLogger()})
	for range maxConcurrentHashes {
		s.hashSlots <- struct{}{}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := httptest.NewRequest(http.MethodPost, "/", nil).WithContext(ctx)
	if _, ok := s.acquireHashSlot(r); ok {
		t.Fatal("slot granted while all are busy")
	}
}

func TestMetricsAccess(t *testing.T) {
	pool, err := db.Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	if err := db.Migrate(pool); err != nil {
		t.Fatal(err)
	}
	logger := testLogger()
	handler := New(Dependencies{Logger: logger, DB: pool, Metrics: metrics.New(),
		Auth: auth.NewService(pool, logger, audit.New(pool, logger)), MetricsToken: "s3cret"}).Handler()

	// An administrator's session reaches it from anywhere.
	admin := &testClient{handler: handler}
	admin.roundTrip(t, http.MethodPost, "/api/v1/auth/bootstrap",
		`{"username":"admin","password":"correct-horse-battery"}`)
	if rec := admin.do(t, http.MethodGet, "/api/v1/metrics", nil); rec.Code != http.StatusOK {
		t.Errorf("admin session = %d, want 200", rec.Code)
	}

	cases := []struct {
		name, remote, header, value string
		want                        int
	}{
		{"loopback", "127.0.0.1:1", "", "", http.StatusOK},
		{"remote", "192.0.2.1:1", "", "", http.StatusUnauthorized},
		{"proxied", "127.0.0.1:1", "X-Forwarded-For", "192.0.2.1", http.StatusUnauthorized},
		{"token", "192.0.2.1:1", "Authorization", "Bearer s3cret", http.StatusOK},
		{"bad token", "192.0.2.1:1", "Authorization", "Bearer nope", http.StatusUnauthorized},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/metrics", nil)
		r.RemoteAddr = c.remote
		if c.header != "" {
			r.Header.Set(c.header, c.value)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		if rec.Code != c.want {
			t.Errorf("%s = %d, want %d", c.name, rec.Code, c.want)
		}
	}
}
