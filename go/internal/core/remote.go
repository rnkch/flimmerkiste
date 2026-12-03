package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rnkch/flimmerkiste/internal/store/db"
)

// The remote playlist is a JSON document at a URL (Settings) that the display follows:
//
//	{"version": 1, "playlist": [
//	  {"id": "trailer-1", "type": "youtube", "url": "https://youtu.be/…"},
//	  {"id": "banner-1", "type": "image", "url": "https://…/banner.png", "duration": 15}]}
//
// Its entries are downloaded like any link and tagged with their id (media.remote_id). Each
// fetch adds what is new, downloads again what has a new URL, removes what is gone and puts the
// remote entries in the document's order, in the places remote entries hold in the playlist.
// Entries added by hand are never touched. A fetch that fails changes nothing.

// SourceRemote is media.source of entries that belong to the remote playlist.
const SourceRemote = "remote"

const (
	remoteMaxBody    = 1 << 20   // the JSON document
	remoteMaxFile    = 100 << 20 // one image
	remoteRetryAfter = time.Hour // a download that failed is tried again after this
	remoteTimeout    = 30 * time.Second
)

var (
	ErrRemoteOff     = errors.New("no remote playlist is set")
	ErrRemoteVersion = errors.New("unsupported remote playlist version (expected 1)")
	ErrRemoteFormat  = errors.New("not a remote playlist: \"playlist\" is missing")
	ErrRemoteURL     = errors.New("the playlist address must start with http:// or https://")
)

// RemoteItem is one entry of the remote playlist.
type RemoteItem struct {
	ID       string  `json:"id"`
	Type     string  `json:"type"` // "youtube" or "video" (yt-dlp), "image" (plain download)
	URL      string  `json:"url"`
	Title    string  `json:"title"`    // optional
	Duration float64 `json:"duration"` // images: seconds on screen; 0 = default
}

func (it RemoteItem) image() bool { return it.Type == "image" }

// seconds is the image display time; 0 = the default setting.
func (it RemoteItem) seconds() int64 {
	if it.Duration <= 0 {
		return 0
	}
	return int64(max(math.Round(it.Duration), 1))
}

// RemoteStatus is what the settings page shows about the remote playlist.
type RemoteStatus struct {
	URL         string
	LastAttempt time.Time
	LastSuccess time.Time
	Items       int    // usable entries in the last document
	Skipped     int    // entries that were left out (unknown type, no id, bad URL)
	Err         string // why the last fetch failed, "" if it worked
}

type remoteState struct {
	run  sync.Mutex // one fetch at a time
	wake chan struct{}

	mu     sync.Mutex
	status RemoteStatus
	order  []string // item ids of the last good document, in its order
}

// RemoteStatus returns the result of the last fetch.
func (s *Service) RemoteStatus() RemoteStatus {
	s.remote.mu.Lock()
	defer s.remote.mu.Unlock()
	return s.remote.status
}

// SetRemoteURL stores the playlist address ("" switches it off; its entries then stay as they
// are) and fetches it right away.
func (s *Service) SetRemoteURL(ctx context.Context, u string) error {
	u = strings.TrimSpace(u)
	if u == "" {
		err := s.ResetSetting(ctx, SettingRemoteURL)
		if err == nil {
			s.remote.mu.Lock()
			s.remote.status = RemoteStatus{}
			s.remote.mu.Unlock()
			s.Hub.Publish(Event{Type: EventRemote})
		}
		return err
	}
	if !httpURL(u) {
		return ErrRemoteURL
	}
	if err := s.SetSetting(ctx, SettingRemoteURL, u); err != nil {
		return err
	}
	s.WakeRemote()
	return nil
}

// WakeRemote makes RunRemotePlaylist fetch now and start its interval again.
func (s *Service) WakeRemote() {
	select {
	case s.remote.wake <- struct{}{}:
	default:
	}
}

// RunRemotePlaylist fetches the remote playlist at start and then every interval (Settings)
// until ctx ends.
func (s *Service) RunRemotePlaylist(ctx context.Context) {
	for ctx.Err() == nil {
		if s.Setting(ctx, SettingRemoteURL) != "" {
			s.FetchRemote(ctx) // errors are logged and shown in RemoteStatus
		}
		every := time.Duration(max(s.SettingInt(ctx, SettingRemoteInterval), 1)) * time.Minute
		select {
		case <-ctx.Done():
		case <-s.remote.wake:
		case <-time.After(every):
		}
	}
}

// FetchRemote fetches the remote playlist and brings the playlist in line with it.
func (s *Service) FetchRemote(ctx context.Context) error {
	u := s.Setting(ctx, SettingRemoteURL)
	if u == "" {
		return ErrRemoteOff
	}
	s.remote.run.Lock()
	defer s.remote.run.Unlock()

	items, skipped, err := s.fetchRemote(ctx, u)
	if err == nil {
		s.remote.mu.Lock()
		s.remote.order = make([]string, len(items))
		for i, it := range items {
			s.remote.order[i] = it.ID
		}
		s.remote.mu.Unlock()
		err = s.reconcileRemote(ctx, items)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	s.remote.mu.Lock()
	prev := s.remote.status
	st := RemoteStatus{URL: u, LastAttempt: time.Now(), LastSuccess: prev.LastSuccess}
	if prev.URL != u {
		st.LastSuccess = time.Time{}
	}
	if err != nil {
		st.Err, st.Items, st.Skipped = err.Error(), prev.Items, prev.Skipped
	} else {
		st.LastSuccess, st.Items, st.Skipped = st.LastAttempt, len(items), len(skipped)
	}
	s.remote.status = st
	s.remote.mu.Unlock()
	s.Hub.Publish(Event{Type: EventRemote})

	// Into the event log only when something changed: a poll every few minutes would push
	// everything else out of it.
	switch {
	case err != nil && (st.Err != prev.Err || prev.URL != u):
		s.Logf(ctx, slog.LevelWarn, "remote playlist failed", "url", u, "err", err)
	case err == nil && (prev.Err != "" || prev.URL != u):
		s.Logf(ctx, slog.LevelInfo, "remote playlist fetched", "url", u, "items", len(items))
	}
	for _, msg := range skipped {
		slog.Warn("remote playlist entry skipped", "why", msg)
	}
	return err
}

// fetchRemote downloads and parses the document.
func (s *Service) fetchRemote(ctx context.Context, u string) ([]RemoteItem, []string, error) {
	ctx, cancel := context.WithTimeout(ctx, remoteTimeout)
	defer cancel()
	resp, err := s.httpOpen(ctx, u, "application/json")
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, remoteMaxBody+1))
	if err != nil {
		return nil, nil, err
	}
	if len(body) > remoteMaxBody {
		return nil, nil, fmt.Errorf("the playlist is larger than %d KB", remoteMaxBody>>10)
	}
	return parseRemote(body)
}

// parseRemote reads a remote playlist. Entries it can't use are left out and described in
// skipped; a document it can't read at all is an error.
func parseRemote(body []byte) (items []RemoteItem, skipped []string, err error) {
	var doc struct {
		Version  int           `json:"version"`
		Playlist *[]RemoteItem `json:"playlist"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, nil, fmt.Errorf("the playlist is not valid JSON: %w", err)
	}
	if doc.Version != 1 {
		return nil, nil, ErrRemoteVersion
	}
	if doc.Playlist == nil {
		return nil, nil, ErrRemoteFormat
	}
	seen := map[string]bool{}
	items = []RemoteItem{}
	for i, it := range *doc.Playlist {
		it.ID, it.URL, it.Title = strings.TrimSpace(it.ID), strings.TrimSpace(it.URL),
			strings.TrimSpace(it.Title)
		it.Type = strings.ToLower(strings.TrimSpace(it.Type))
		switch {
		case it.ID == "":
			skipped = append(skipped, fmt.Sprintf("entry %d has no id", i+1))
			continue
		case seen[it.ID]:
			skipped = append(skipped, fmt.Sprintf("%q appears twice", it.ID))
			continue
		case !httpURL(it.URL):
			skipped = append(skipped, fmt.Sprintf("%q has no http(s) url", it.ID))
			continue
		}
		switch it.Type {
		case "image":
		case "youtube", "video":
			it.Type = "video"
		default:
			skipped = append(skipped, fmt.Sprintf("%q has the unknown type %q", it.ID, it.Type))
			continue
		}
		seen[it.ID] = true
		items = append(items, it)
	}
	return items, skipped, nil
}

func httpURL(u string) bool {
	p, err := url.Parse(u)
	return err == nil && (p.Scheme == "http" || p.Scheme == "https") && p.Host != ""
}

// reconcileRemote downloads what is new or changed, removes what is gone and puts the remote
// entries in order.
func (s *Service) reconcileRemote(ctx context.Context, items []RemoteItem) error {
	media, err := s.st.ListRemoteMedia(ctx)
	if err != nil {
		return err
	}
	jobs, err := s.st.ListActiveRemoteJobs(ctx)
	if err != nil {
		return err
	}
	rows := map[string][]db.Media{}
	for _, m := range media {
		rows[m.RemoteID] = append(rows[m.RemoteID], m)
	}
	pending := map[string]db.Job{}
	for _, j := range jobs {
		pending[j.RemoteID] = j
	}
	want := map[string]bool{}

	for _, it := range items {
		want[it.ID] = true
		have := rows[it.ID]
		if i := slices.IndexFunc(
			have,
			func(m db.Media) bool { return m.RemoteURL == it.URL },
		); i >= 0 {
			cur := have[i]
			// Copies of an older URL that a finished download couldn't replace (it was locked).
			for _, old := range slices.Delete(slices.Clone(have), i, i+1) {
				s.removeRemote(ctx, old)
			}
			// A duration in the document wins; without one, a time set by hand stays.
			if dur := it.seconds(); dur > 0 && cur.Kind == "image" {
				if cur.ImageDurationS != dur {
					if err := s.SetImageDuration(ctx, cur.ID, int(dur)); err != nil {
						slog.Warn("remote image duration", "id", it.ID, "err", err)
					}
				}
			}
			continue
		}
		if j, ok := pending[it.ID]; ok {
			if j.URL == it.URL {
				continue // already on its way
			}
			s.CancelJob(ctx, j.ID) // for a URL that is no longer wanted
		}
		if f, err := s.st.LatestFailedRemoteJob(
			ctx,
			db.LatestFailedRemoteJobParams{RemoteID: it.ID, URL: it.URL},
		); err == nil {
			if t, err := time.Parse(time.RFC3339, f.UpdatedAt); err == nil &&
				time.Since(t) < remoteRetryAfter {
				continue
			}
		}
		title := it.Title
		if title == "" {
			title = it.ID // videos get theirs from yt-dlp (resolveRemoteFormat)
		}
		p := db.InsertJobParams{
			Source: "url", URL: it.URL, Title: title, OrigName: title,
			ImageDurationS: it.seconds(), RemoteID: it.ID, Direct: boolInt(it.image()),
		}
		if len(have) > 0 { // a new URL: the download takes the old copy's place
			p.ReplacesMediaID = have[0].ID
		}
		if _, err := s.enqueue(ctx, p); err != nil {
			return err
		}
	}

	for id, list := range rows {
		if !want[id] {
			for _, m := range list {
				s.removeRemote(ctx, m)
			}
		}
	}
	for id, j := range pending {
		if !want[id] {
			s.CancelJob(ctx, j.ID)
		}
	}
	return s.arrangeRemote(ctx)
}

// removeRemote deletes an entry the remote playlist no longer has. The one on screen stays while
// playback is locked; the next fetch tries again.
func (s *Service) removeRemote(ctx context.Context, m db.Media) {
	err := s.Delete(ctx, m.ID)
	switch {
	case errors.Is(err, ErrLocked):
		slog.Info("remote entry kept while locked", "title", m.Title)
	case err != nil && !errors.Is(err, ErrNotFound):
		slog.Warn("remove remote entry", "title", m.Title, "err", err)
	}
}

// arrangeRemote puts the remote entries in the order of the last good document, in the places
// remote entries hold in the playlist; the other entries keep theirs.
func (s *Service) arrangeRemote(ctx context.Context) error {
	s.remote.mu.Lock()
	rank := map[string]int{}
	for i, id := range s.remote.order {
		rank[id] = i
	}
	s.remote.mu.Unlock()
	if len(rank) == 0 {
		return nil // nothing fetched since the start
	}
	s.plMu.Lock()
	defer s.plMu.Unlock()
	moved := false
	err := s.st.Tx(ctx, func(q *db.Queries) error {
		list, err := q.ListMedia(ctx)
		if err != nil {
			return err
		}
		var remote []db.Media
		for _, m := range list {
			if m.RemoteID != "" {
				remote = append(remote, m)
			}
		}
		pos := func(m db.Media) int {
			if r, ok := rank[m.RemoteID]; ok {
				return r
			}
			return len(rank) // on its way out: after the others
		}
		slices.SortStableFunc(remote, func(a, b db.Media) int { return pos(a) - pos(b) })
		order := make([]int64, len(list))
		next := 0
		for i, m := range list {
			order[i] = m.ID
			if m.RemoteID != "" {
				order[i] = remote[next].ID
				next++
			}
		}
		if slices.Equal(order, ids(list)) {
			return nil
		}
		moved = true
		return reorder(ctx, q, order)
	})
	if err != nil || !moved {
		return err
	}
	return s.changed(ctx)
}

// httpOpen GETs u (http or https) and returns the response if the server answered 200.
func (s *Service) httpOpen(ctx context.Context, u, accept string) (*http.Response, error) {
	if !httpURL(u) {
		return nil, fmt.Errorf("refusing to download from %q", u)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "flimmerkiste/"+Version())
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, &httpError{URL: u, Status: resp.Status, Code: resp.StatusCode}
	}
	return resp, nil
}

// httpDownload fetches a plain file (an image of the remote playlist) into TmpDir as
// "url-<job id><ext>", like a yt-dlp download, so cancelling and cleaning up find it.
func (s *Service) httpDownload(ctx context.Context, j db.Job) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	resp, err := s.httpOpen(ctx, j.URL, "")
	if err != nil {
		return "", fmt.Errorf("download failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.ContentLength > remoteMaxFile {
		return "", fmt.Errorf("download failed: larger than %d MB", remoteMaxFile>>20)
	}
	dst := filepath.Join(s.cfg.TmpDir, fmt.Sprintf("url-%d%s", j.ID, fileExt(j.URL, resp)))
	f, err := os.Create(dst)
	if err != nil {
		return "", err
	}
	pw := &progressWriter{s: s, ctx: ctx, jobID: j.ID, total: resp.ContentLength, last: -1}
	n, err := io.Copy(io.MultiWriter(f, pw), io.LimitReader(resp.Body, remoteMaxFile+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > remoteMaxFile {
		err = fmt.Errorf("larger than %d MB", remoteMaxFile>>20)
	}
	if err != nil {
		os.Remove(dst)
		return "", fmt.Errorf("download failed: %w", err)
	}
	return dst, nil
}

// fileExt is the extension for a downloaded file: from the URL's path, else from the
// Content-Type. It only names the file; ffprobe decides what it is.
func fileExt(u string, resp *http.Response) string {
	if p, err := url.Parse(u); err == nil {
		if ext := strings.ToLower(filepath.Ext(p.Path)); plainExt.MatchString(ext) {
			return ext
		}
	}
	ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch ct {
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	}
	return ".bin"
}

// progressWriter reports download progress of a job while it is written.
type progressWriter struct {
	s           *Service
	ctx         context.Context
	jobID       int64
	total, done int64
	last        int
}

func (w *progressWriter) Write(p []byte) (int, error) {
	w.done += int64(len(p))
	if w.total > 0 {
		if pct := min(int(w.done*100/w.total), 99); pct > w.last {
			w.last = pct
			w.s.progress(w.ctx, w.jobID, "download", pct)
		}
	}
	return len(p), nil
}
