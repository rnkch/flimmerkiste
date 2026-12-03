package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/rnkch/flimmerkiste/internal/store/db"
)

// The ids and URLs in these tests are made up.

func TestParseRemote(t *testing.T) {
	items, skipped, err := parseRemote([]byte(`{
		"version": 1, "format": "4:3",
		"playlist": [
			{"id": "trailer-1", "type": "youtube", "url": "https://youtu.be/xyz?si=abc"},
			{"id": "banner-1", "type": "image", "url": "https://example.test/b1.png", "duration": 15},
			{"id": "", "type": "image", "url": "https://example.test/x.png"},
			{"id": "banner-1", "type": "image", "url": "https://example.test/dup.png"},
			{"id": "file", "type": "file:", "url": "file:///etc/passwd"},
			{"id": "doc", "type": "pdf", "url": "https://example.test/a.pdf"},
			{"id": "clip", "type": "Video", "url": "http://example.test/c.mp4", "title": " Clip "}
		]}`))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, it := range items {
		got = append(got, it.ID+":"+it.Type+":"+it.Title)
	}
	want := []string{"trailer-1:video:", "banner-1:image:", "clip:video:Clip"}
	if !slices.Equal(got, want) {
		t.Fatalf("items %v, want %v", got, want)
	}
	if items[1].seconds() != 15 || items[0].seconds() != 0 {
		t.Fatalf("durations %d %d", items[1].seconds(), items[0].seconds())
	}
	if len(skipped) != 4 {
		t.Fatalf("skipped %q", skipped)
	}

	if items, _, err := parseRemote([]byte(`{"version": 1, "playlist": []}`)); err != nil ||
		len(items) != 0 {
		t.Fatalf("empty playlist: %v %v", items, err)
	}
	for body, want := range map[string]error{
		`{"version": 2, "playlist": []}`: ErrRemoteVersion,
		`{"version": 1}`:                 ErrRemoteFormat,
	} {
		if _, _, err := parseRemote([]byte(body)); err != want {
			t.Errorf("%s: %v, want %v", body, err, want)
		}
	}
	if _, _, err := parseRemote([]byte(`<html>`)); err == nil {
		t.Error("HTML accepted as a playlist")
	}
}

func TestPickRemoteFormat(t *testing.T) {
	b, err := os.ReadFile("testdata/ytdlp-bigbuckbunny.json")
	if err != nil {
		t.Fatal(err)
	}
	var yi ytInfo
	if err := json.Unmarshal(b, &yi); err != nil {
		t.Fatal(err)
	}
	info, err := chooseFormats("https://example.invalid/v", yi)
	if err != nil {
		t.Fatal(err)
	}
	if f, ok := pickRemoteFormat(info); !ok || f.Height != 720 || f.Slow {
		t.Fatalf("picked %+v", f)
	}

	f := func(id string, h int, fps float64, vcodec string) ytFormat {
		return ytFormat{ID: id, VCodec: vcodec, ACodec: "mp4a.40.2", Height: h, FPS: fps}
	}
	const avc, vp9 = "avc1.640028", "vp09.00.40.08"
	cases := []struct {
		name    string
		formats []ytFormat
		want    string
	}{
		{"720p, lowest frame rate", []ytFormat{
			f("a", 1080, 30, avc), f("b", 720, 60, avc), f("c", 720, 30, avc), f("d", 480, 30, avc),
		}, "c"},
		{"no 720p: largest H.264 below, not 1080p", []ytFormat{
			f("a", 1080, 30, avc), f("b", 576, 25, avc), f("c", 360, 25, avc), f("d", 720, 30, vp9),
		}, "b"},
		{"only bigger: the automatic choice", []ytFormat{f("a", 1080, 30, avc)}, "a"},
	}
	for _, c := range cases {
		info, err := chooseFormats("https://x", ytInfo{Formats: c.formats})
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := pickRemoteFormat(info); got.Spec != c.want {
			t.Errorf("%s: picked %q, want %q", c.name, got.Spec, c.want)
		}
	}
}

// remoteServer serves a playlist document that the test changes, and the files it names.
type remoteServer struct {
	*httptest.Server
	mu  sync.Mutex
	doc string
}

func (rs *remoteServer) set(format string, args ...any) {
	rs.mu.Lock()
	rs.doc = fmt.Sprintf(format, args...)
	rs.mu.Unlock()
}

func newRemoteServer(t *testing.T, dir string) *remoteServer {
	rs := &remoteServer{}
	files := http.FileServer(http.Dir(dir))
	rs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/playlist.json" {
			rs.mu.Lock()
			defer rs.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(rs.doc))
			return
		}
		files.ServeHTTP(w, r)
	}))
	t.Cleanup(rs.Close)
	return rs
}

// TestRemotePlaylistSync follows a remote playlist through additions, a new order, a new URL,
// a new display time, removals and a broken document, next to an entry added by hand.
func TestRemotePlaylistSync(t *testing.T) {
	for _, bin := range []string{"yt-dlp", "ffmpeg"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin + " not installed")
		}
	}
	s, _ := newTestService(t)
	s.cfg.VideoEncoder = "libx264"
	s.cfg.YtDlp = "yt-dlp"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dir := t.TempDir()
	for _, c := range []string{"red", "green", "blue"} {
		exec.Command("ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", "color="+c+":s=320x240",
			"-frames:v", "1", filepath.Join(dir, c+".png")).Run()
	}
	exec.Command("ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc=s=640x360:d=2:r=25",
		"-pix_fmt", "yuv420p", filepath.Join(dir, "clip.mp4")).Run()
	rs := newRemoteServer(t, dir)
	go s.RunWorker(ctx)

	// remote lists the entries as "remote id:title:seconds", manual ones as "-:title".
	remote := func() []string {
		list, err := s.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for i, m := range list {
			if int(m.Position) != i+1 {
				t.Fatalf("positions not contiguous: %+v", list)
			}
			switch {
			case m.RemoteID == "":
				out = append(out, "-:"+m.Title)
			case m.Kind == "image":
				out = append(out, fmt.Sprintf("%s:%s:%d", m.RemoteID, m.Title, m.ImageDurationS))
			default:
				out = append(out, m.RemoteID+":"+m.Kind)
			}
		}
		return out
	}
	waitFor := func(want ...string) {
		t.Helper()
		deadline := time.Now().Add(90 * time.Second)
		for time.Now().Before(deadline) {
			if slices.Equal(remote(), want) {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		jobs, _ := s.RecentJobs(ctx, 10)
		for _, j := range jobs {
			t.Logf("job %d %s %s %s", j.ID, j.RemoteID, j.State, j.Error)
		}
		t.Fatalf("playlist %q, want %q", remote(), want)
	}

	if err := s.FetchRemote(ctx); err != ErrRemoteOff {
		t.Fatalf("without an address: %v", err)
	}
	if err := s.SetRemoteURL(ctx, "ftp://example.test/p.json"); err != ErrRemoteURL {
		t.Fatalf("ftp address: %v", err)
	}
	addN(t, s, 1) // "a.png", added by hand
	if err := s.SetSetting(ctx, SettingRemoteURL, rs.URL+"/playlist.json"); err != nil {
		t.Fatal(err)
	}

	// Additions: they arrive at the end, in the document's order.
	rs.set(`{"version": 1, "playlist": [
		{"id": "r", "type": "image", "url": "%[1]s/red.png", "duration": 7},
		{"id": "v", "type": "youtube", "url": "%[1]s/clip.mp4"},
		{"id": "g", "type": "image", "url": "%[1]s/green.png", "title": "Grün"}]}`, rs.URL)
	if err := s.FetchRemote(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor("-:a.png", "r:r:7", "v:video", "g:Grün:5")
	if st := s.RemoteStatus(); st.Items != 3 || st.Err != "" || st.LastSuccess.IsZero() {
		t.Fatalf("status %+v", st)
	}
	list, _ := s.List(ctx)
	if v := list[2]; v.Source != SourceRemote || v.RemoteURL != rs.URL+"/clip.mp4" ||
		v.Title != "clip" {
		t.Fatalf("video entry %+v", v)
	}
	// Fetching the same document again changes nothing and downloads nothing.
	if err := s.FetchRemote(ctx); err != nil {
		t.Fatal(err)
	}
	if jobs, _ := s.ActiveJobs(ctx); len(jobs) != 0 {
		t.Fatalf("same document queued %d jobs", len(jobs))
	}

	// The entry added by hand moves between the remote ones and stays there.
	if err := s.Move(ctx, list[0].ID, 3); err != nil {
		t.Fatal(err)
	}
	// New order, and "r" has a new URL and display time: its new copy takes its place.
	rs.set(`{"version": 1, "playlist": [
		{"id": "g", "type": "image", "url": "%[1]s/green.png", "title": "Grün"},
		{"id": "v", "type": "youtube", "url": "%[1]s/clip.mp4"},
		{"id": "r", "type": "image", "url": "%[1]s/blue.png", "duration": 9}]}`, rs.URL)
	if err := s.FetchRemote(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor("g:Grün:5", "v:video", "-:a.png", "r:r:9")
	if list, _ = s.List(ctx); list[3].RemoteURL != rs.URL+"/blue.png" {
		t.Fatalf("not replaced: %+v", list[3])
	}

	// Removals; and a display time from the document wins over the one there. The title is
	// only taken when an entry is downloaded: a renamed entry keeps its name.
	var old db.Media
	for _, m := range list {
		if m.RemoteID == "r" {
			old = m
		}
	}
	rs.set(`{"version": 1, "playlist": [
		{"id": "g", "type": "image", "url": "%[1]s/green.png", "duration": 20}]}`, rs.URL)
	if err := s.FetchRemote(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor("g:Grün:20", "-:a.png")
	if _, err := os.Stat(s.MediaPath(old)); !os.IsNotExist(err) {
		t.Fatalf("file of a removed entry is still there: %v", err)
	}

	// A broken document changes nothing.
	rs.set(`<html>maintenance</html>`)
	if err := s.FetchRemote(ctx); err == nil {
		t.Fatal("broken document accepted")
	}
	waitFor("g:Grün:20", "-:a.png")
	if st := s.RemoteStatus(); st.Err == "" || st.LastSuccess.IsZero() || st.Items != 1 {
		t.Fatalf("status after a failed fetch %+v", st)
	}

	// An empty playlist removes the remote entries, never the others.
	rs.set(`{"version": 1, "playlist": []}`)
	if err := s.FetchRemote(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor("-:a.png")
}
