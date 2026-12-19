package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/Jishnu-Prasad888/popcorn/internal/authz"
	"github.com/Jishnu-Prasad888/popcorn/internal/catalog"
	"github.com/Jishnu-Prasad888/popcorn/internal/librarydb"
)

// TestPlaybackHonoursFileAndFolderDenies: a deny on a folder or a file closes
// every playback route for it, not only downloads.
func TestPlaybackHonoursFileAndFolderDenies(t *testing.T) {
	_, admin, viewer, libID := newAuthzTestServer(t)
	root := libraryRoot(t, admin, libID)
	files := map[string]string{
		"pub":    "Movies/Heat (1995)/Heat (1995).mp4",
		"secret": "private/Alien (1979)/Alien (1979).mp4",
		"single": "Movies/Brazil (1985)/Brazil (1985).mp4",
	}
	for id, rel := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("video"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := seedLibraryFile(t, root, id, rel, 5); err != nil {
			t.Fatal(err)
		}
	}
	db, release, err := librarydb.Acquire(filepath.Join(root, ".popcorn"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := catalog.Sync(context.Background(), db, catalog.KindMixed); err != nil {
		t.Fatal(err)
	}

	vid := viewerID(t, admin)
	grantCap(t, admin, libID, vid, authz.LibraryKey(libID), []string{"read"})
	denyCap(t, admin, libID, vid, authz.FolderKey(libID, "private"), []string{"read"})
	denyCap(t, admin, libID, vid, authz.FileKey(libID, files["single"]), []string{"read"})

	base := "/api/v1/libraries/" + libID
	for id := range files {
		itemType, itemID, err := catalog.NewStore(db, libID).ItemForFile(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		for _, url := range []string{
			base + "/files/" + id + "/direct",
			base + "/files/" + id + "/stream",
			base + "/files/" + id + "/decide",
			base + "/files/" + id + "/keyframe?at=1",
			base + "/files/" + id + "/subtitles/e0.vtt",
			base + "/play/" + itemType + "/" + itemID,
		} {
			code := viewer.do(t, http.MethodGet, url, nil).Code
			if denied := code == http.StatusForbidden; denied != (id != "pub") {
				t.Errorf("viewer GET %s = %d, denied should be %v", url, code, id != "pub")
			}
			if code := admin.do(t, http.MethodGet, url, nil).Code; code == http.StatusForbidden {
				t.Errorf("admin GET %s = 403", url)
			}
		}
	}
}

func libraryRoot(t *testing.T, admin *testClient, libID string) string {
	t.Helper()
	rec := admin.do(t, http.MethodGet, "/api/v1/libraries/"+libID, nil)
	var body struct {
		Library libraryResponse `json:"library"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Library.Root == "" {
		t.Fatalf("library = %s (%v)", rec.Body.String(), err)
	}
	return body.Library.Root
}
