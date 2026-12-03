package core

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rnkch/flimmerkiste/internal/store/db"
	"github.com/rnkch/flimmerkiste/internal/sysinfo"
)

var (
	ErrPlaylist = errors.New("playlists are not supported, use a single video")
	ErrLive     = errors.New("live streams can't be downloaded, play them directly")
	ErrNoVideo  = errors.New("no video found at this URL")
)

// URLInfo is what yt-dlp reports about a URL, reduced to what the UI needs.
type URLInfo struct {
	URL       string
	Title     string
	Thumbnail string
	Site      string
	Duration  float64
	Live      bool        // can only be played directly, not downloaded
	Formats   []URLFormat // video formats, lowest resolution first
	Auto      string      // Spec of the format chosen for the CRT
	// The link was a playlist (a series page, a channel): this is its first video, which is
	// also what mpv would play. PlaylistCount is the number of videos in it.
	PlaylistTitle string
	PlaylistCount int
	Unprobed      string // yt-dlp's complaint when it couldn't list formats; the link may still play
}

// ProbeError is yt-dlp failing to analyse a URL. mpv's own yt-dlp hook often still manages, so
// the UI offers to play such a link anyway.
type ProbeError struct{ Msg string }

func (e *ProbeError) Error() string { return "yt-dlp: " + e.Msg }

// UnprobedInfo describes a link yt-dlp couldn't analyse: no formats, play directly only.
func UnprobedInfo(u string, e *ProbeError) URLInfo {
	title := u
	if p, err := url.Parse(u); err == nil {
		title = p.Host + p.Path
	}
	return URLInfo{URL: u, Title: title, Site: "?", Live: true, Unprobed: e.Msg}
}

// Format returns the format with the given spec (the automatic one if spec is empty).
func (info URLInfo) Format(spec string) (URLFormat, bool) {
	if spec == "" {
		spec = info.Auto
	}
	for _, f := range info.Formats {
		if f.Spec == spec {
			return f, true
		}
	}
	return URLFormat{}, false
}

// URLFormat is one downloadable video format (paired with the best audio
// when the video has none of its own).
type URLFormat struct {
	Spec   string // yt-dlp -f value, e.g. "298+140"
	Height int
	FPS    int
	Codec  string // H.264, VP9, AV1, ...
	Size   int64  // estimated bytes, video + audio; 0 = unknown
	Slow   bool   // the Pi has to decode this codec in software
}

func (f URLFormat) Auto(info URLInfo) bool { return f.Spec == info.Auto }

// Heavy reports a format that is too much for a Raspberry Pi 3: above 1080 lines, 1080p at more
// than 30 frames (the hardware decoder manages 1080p30), or software decoding of anything bigger
// than SD. It is never chosen automatically; the list says so.
func (f URLFormat) Heavy() bool {
	return f.Height > 1080 || (f.Height > 720 && f.FPS > 30) || (f.Slow && f.Height > 480)
}

type ytFormat struct {
	ID             string  `json:"format_id"`
	Ext            string  `json:"ext"`
	VCodec         string  `json:"vcodec"`
	ACodec         string  `json:"acodec"`
	Height         int     `json:"height"`
	FPS            float64 `json:"fps"`
	TBR            float64 `json:"tbr"`
	ABR            float64 `json:"abr"`
	Filesize       int64   `json:"filesize"`
	FilesizeApprox int64   `json:"filesize_approx"`
	Protocol       string  `json:"protocol"`
}

type ytInfo struct {
	Type       string     `json:"_type"`
	Title      string     `json:"title"`
	Thumbnail  string     `json:"thumbnail"`
	Extractor  string     `json:"extractor_key"`
	Duration   float64    `json:"duration"`
	IsLive     bool       `json:"is_live"`
	WebpageURL string     `json:"webpage_url"`
	Formats    []ytFormat `json:"formats"`
}

// ProbeURL asks yt-dlp what can be downloaded from url (nothing is downloaded).
func (s *Service) ProbeURL(ctx context.Context, url string) (URLInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	out, err := s.ytdlp(ctx, "-J", "--no-playlist", "--no-warnings", "--", url).
		Output()
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			return URLInfo{}, fmt.Errorf("yt-dlp: %w", err)
		}
		// A playlist with one broken video makes yt-dlp exit with an error, yet it still prints
		// the playlist: that is a playlist, not a failure.
		var pl ytInfo
		if json.Unmarshal(out, &pl) == nil && (pl.Type == "playlist" || pl.Type == "multi_video") {
			return s.probeFirstOfPlaylist(ctx, url)
		}
		return URLInfo{}, &ProbeError{Msg: lastLine(ee.Stderr)}
	}
	var yi ytInfo
	if err := json.Unmarshal(out, &yi); err != nil {
		return URLInfo{}, err
	}
	info, err := chooseFormats(url, yi)
	if errors.Is(err, ErrPlaylist) {
		return s.probeFirstOfPlaylist(ctx, url)
	}
	return info, err
}

// probeFirstOfPlaylist handles a link that turns out to be a playlist (arte.tv series pages
// and the like): it takes the first video, as mpv does when it is given such a link, and says
// how many there are. yt-dlp lists the entries without opening them (--flat-playlist).
func (s *Service) probeFirstOfPlaylist(ctx context.Context, link string) (URLInfo, error) {
	out, err := s.ytdlp(ctx, "-J", "--flat-playlist", "--no-warnings", "--", link).
		Output()
	if err != nil {
		return URLInfo{}, ErrPlaylist
	}
	var list struct {
		Title   string `json:"title"`
		Entries []struct {
			URL string `json:"url"`
		} `json:"entries"`
	}
	if json.Unmarshal(out, &list) != nil || len(list.Entries) == 0 || list.Entries[0].URL == "" ||
		list.Entries[0].URL == link {
		return URLInfo{}, ErrPlaylist
	}
	// The first video, or the next one when it can't be opened (unavailable, geo-blocked).
	var lastErr error = ErrPlaylist
	for i, e := range list.Entries {
		if i == 3 || e.URL == "" {
			break
		}
		info, err := s.probeEntry(ctx, e.URL)
		if err != nil {
			lastErr = err
			continue
		}
		info.PlaylistTitle, info.PlaylistCount = list.Title, len(list.Entries)
		return info, nil
	}
	return URLInfo{}, lastErr
}

// probeEntry analyses one video of a playlist.
func (s *Service) probeEntry(ctx context.Context, first string) (URLInfo, error) {
	out, err := s.ytdlp(ctx, "-J", "--no-playlist", "--no-warnings", "--", first).
		Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return URLInfo{}, &ProbeError{Msg: lastLine(ee.Stderr)}
		}
		return URLInfo{}, err
	}
	var yi ytInfo
	if err := json.Unmarshal(out, &yi); err != nil {
		return URLInfo{}, err
	}
	return chooseFormats(first, yi)
}

// chooseFormats builds the format list and picks the automatic choice:
// H.264 (the Pi decodes it in hardware) at the smallest resolution of at
// least 576 lines, so the PAL picture is scaled down, never up.
func chooseFormats(url string, yi ytInfo) (URLInfo, error) {
	if yi.Type == "playlist" || yi.Type == "multi_video" {
		return URLInfo{}, ErrPlaylist
	}
	info := URLInfo{
		URL:       url,
		Title:     yi.Title,
		Thumbnail: yi.Thumbnail,
		Site:      yi.Extractor,
		Duration:  yi.Duration,
		Live:      yi.IsLive,
	}
	if yi.WebpageURL != "" {
		info.URL = yi.WebpageURL
	}

	size := func(f ytFormat) int64 {
		switch {
		case f.Filesize > 0:
			return f.Filesize
		case f.FilesizeApprox > 0:
			return f.FilesizeApprox
		case f.TBR > 0 && yi.Duration > 0:
			return int64(f.TBR * 125 * yi.Duration) // kbit/s -> bytes
		}
		return 0
	}

	// Best audio-only track: AAC first (copied as is), never YouTube's "-drc" variants.
	var audio *ytFormat
	audioScore := func(f ytFormat) float64 {
		s := f.ABR + f.TBR
		if strings.HasPrefix(f.ACodec, "mp4a") {
			s += 10000
		}
		return s
	}
	for i, f := range yi.Formats {
		if f.VCodec != "none" || f.ACodec == "" || f.ACodec == "none" ||
			strings.Contains(f.ID, "drc") {
			continue
		}
		if audio == nil || audioScore(f) > audioScore(*audio) {
			audio = &yi.Formats[i]
		}
	}

	// One entry per resolution/codec/frame rate; direct downloads beat HLS.
	type key struct {
		h, fps int
		codec  string
	}
	best := map[key]ytFormat{}
	for _, f := range yi.Formats {
		if f.VCodec == "none" || f.Height == 0 || f.Protocol == "mhtml" {
			continue
		}
		k := key{f.Height, int(math.Round(f.FPS)), codecName(f.VCodec)}
		if old, ok := best[k]; !ok ||
			(strings.HasPrefix(old.Protocol, "m3u8") && !strings.HasPrefix(f.Protocol, "m3u8")) {
			best[k] = f
		}
	}
	for k, f := range best {
		uf := URLFormat{
			Spec:   f.ID,
			Height: k.h,
			FPS:    k.fps,
			Codec:  k.codec,
			Size:   size(f),
			Slow:   k.codec != "H.264",
		}
		if f.ACodec == "none" || f.ACodec == "" {
			if audio == nil {
				continue // video without any audio track: skip
			}
			uf.Spec += "+" + audio.ID
			if a := size(*audio); a > 0 && uf.Size > 0 {
				uf.Size += a
			}
		}
		info.Formats = append(info.Formats, uf)
	}
	if len(info.Formats) == 0 {
		// Formats without height (e.g. a plain file): let yt-dlp pick.
		if len(yi.Formats) == 0 {
			return URLInfo{}, ErrNoVideo
		}
		info.Formats = []URLFormat{{Spec: "b", Codec: "?"}}
		info.Auto = "b"
		return info, nil
	}
	sort.Slice(info.Formats, func(i, j int) bool {
		a, b := info.Formats[i], info.Formats[j]
		if a.Height != b.Height {
			return a.Height < b.Height
		}
		if a.Slow != b.Slow {
			return !a.Slow
		}
		return a.FPS < b.FPS
	})

	// Automatic choice: smallest fast (H.264) format with at least 576 lines,
	// lower frame rate first; else the largest fast one; else the smallest
	// slow one with at least 576 lines; else the largest of all.
	pick := func(fast bool) string {
		var largest string
		for _, f := range info.Formats { // sorted: height asc, then fps asc
			if f.Slow == fast || f.Heavy() {
				continue
			}
			if f.Height >= 576 {
				return f.Spec
			}
			largest = f.Spec
		}
		return largest
	}
	if info.Auto = pick(true); info.Auto == "" {
		info.Auto = pick(false)
	}
	if info.Auto == "" { // everything is heavy: take the smallest
		info.Auto = info.Formats[0].Spec
	}
	return info, nil
}

// remoteHeight is the resolution videos of the remote playlist are downloaded at.
const remoteHeight = 720

// pickRemoteFormat chooses a format without anyone to ask (remote playlist): H.264 at
// remoteHeight lines (the lowest frame rate there), else the largest H.264 format below it that
// isn't too heavy for the Pi, else the automatic choice. Unlike info.Auto ("smallest H.264 with
// at least 576 lines") this doesn't end up at 1080p on sites without a 720p format.
func pickRemoteFormat(info URLInfo) (URLFormat, bool) {
	var best URLFormat
	found := false
	for _, f := range info.Formats { // height asc, H.264 first, then fps asc
		if f.Slow || f.Heavy() || f.Height > remoteHeight {
			continue
		}
		if f.Height == remoteHeight {
			return f, true
		}
		if !found || f.Height > best.Height {
			best, found = f, true
		}
	}
	if found {
		return best, true
	}
	return info.Format("")
}

// resolveRemoteFormat probes a remote playlist video and fills in the job's format (720p, see
// pickRemoteFormat) and, when the playlist gave none, its title.
func (s *Service) resolveRemoteFormat(ctx context.Context, j db.Job) (db.Job, error) {
	info, err := s.ProbeURL(ctx, j.URL)
	if err != nil {
		return j, err
	}
	if info.Live {
		return j, ErrLive
	}
	f, ok := pickRemoteFormat(info)
	if !ok {
		return j, ErrNoVideo
	}
	j.Format = f.Spec
	if j.Title == "" || j.Title == j.RemoteID {
		if info.Title != "" {
			j.Title = info.Title
		}
	}
	return j, nil
}

func codecName(vcodec string) string {
	switch {
	case strings.HasPrefix(vcodec, "avc1"), vcodec == "h264":
		return "H.264"
	case strings.HasPrefix(vcodec, "vp09"), strings.HasPrefix(vcodec, "vp9"):
		return "VP9"
	case strings.HasPrefix(vcodec, "av01"):
		return "AV1"
	case strings.HasPrefix(vcodec, "hev1"), strings.HasPrefix(vcodec, "hvc1"):
		return "HEVC"
	}
	return vcodec
}

// EnqueueURL queues a download; the worker fetches it with yt-dlp and then
// transcodes it like any upload. size is the expected download size (0 = unknown).
func (s *Service) EnqueueURL(
	ctx context.Context,
	url, format, title string,
	c Caption,
	size int64,
) (db.Job, error) {
	if IsDirectStream(url) {
		return db.Job{}, ErrLive
	}
	if free, _, err := sysinfo.DiskFree(
		s.cfg.TmpDir,
	); err == nil && size > 0 &&
		uint64(size)+200<<20 > free {
		return db.Job{}, fmt.Errorf(
			"not enough disk space: %d MB free, download is about %d MB",
			free>>20,
			size>>20,
		)
	}
	if c.Title != "" {
		title = c.Title
	}
	return s.enqueue(ctx, db.InsertJobParams{
		Source:   "url",
		URL:      url,
		Format:   format,
		Title:    title,
		OrigName: title,
		WantPosition: int64(
			c.Position,
		),
		ImageDurationS: int64(c.Seconds),
		NoTranscode:    boolInt(c.NoTranscode),
	})
}

// download fetches a URL job with yt-dlp into TmpDir and returns the file.
const progressMarker = "FLIMMERPROGRESS"

// parseProgress reads a yt-dlp progress line printed by our template,
// "FLIMMERPROGRESS <format id> <percent>". The percent is padded ("  4.2%") and
// "N/A" when the server sends no size; then ok is false.
func parseProgress(line string) (id string, pct float64, ok bool) {
	f := strings.Fields(line)
	if len(f) != 3 || f[0] != progressMarker {
		return "", 0, false
	}
	pct, err := strconv.ParseFloat(strings.TrimSuffix(f[2], "%"), 64)
	if err != nil {
		return "", 0, false
	}
	return f[1], pct, true
}

// ytdlp builds a yt-dlp command that runs at a low priority (nice 15, on top of the service's
// own): starting it, and the JavaScript runtime it uses for YouTube, takes a lot of CPU, and
// playback must not stutter meanwhile. Children inherit the priority, deno included.
func (s *Service) ytdlp(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "nice", append([]string{"-n", "15", s.cfg.YtDlp}, args...)...)
}

// YtDlpNiceWrapper writes a small script that runs yt-dlp at a low priority and returns its
// path. mpv starts yt-dlp itself when it plays a web link (ytdl_hook), as a child of mpv, which
// has a high priority of its own; mpv's ytdl_path points at this script instead.
func YtDlpNiceWrapper(dir string) (string, error) {
	path := filepath.Join(dir, "yt-dlp-nice")
	const script = "#!/bin/sh\nexec nice -n 15 yt-dlp \"$@\"\n"
	if b, err := os.ReadFile(path); err == nil && string(b) == script {
		return path, nil
	}
	if err := os.WriteFile(path+".tmp", []byte(script), 0o755); err != nil {
		return "", err
	}
	return path, os.Rename(path+".tmp", path)
}

func (s *Service) download(ctx context.Context, j db.Job) (string, error) {
	parts := strings.Count(j.Format, "+") + 1
	cmd := s.ytdlp(
		ctx,
		"--no-playlist",
		"--no-warnings",
		"--no-mtime",
		"--newline",
		"--progress",
		"-f",
		j.Format,
		"--merge-output-format",
		"mkv",
		"-o",
		filepath.Join(s.cfg.TmpDir, fmt.Sprintf("url-%d.%%(ext)s", j.ID)),
		// "download:" selects the template for download progress; it is not
		// printed. The marker is what we look for: "FLIMMERPROGRESS mp4   4.2%".
		"--progress-template",
		"download:"+progressMarker+" %(info.format_id)s %(progress._percent_str)s",
		"--print",
		"after_move:FILE:%(filepath)s",
		"--",
		j.URL,
	)
	killGroupOnCancel(cmd) // the standalone yt-dlp runs as two processes, plus ffmpeg for merging
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	var stderr tailBuffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("yt-dlp: %w", err)
	}
	var file, lastID string
	done, last := -1, -1
	sc := bufio.NewScanner(stdout)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if f, ok := strings.CutPrefix(line, "FILE:"); ok {
			file = f
			continue
		}
		id, pct, ok := parseProgress(line)
		if !ok {
			continue
		}
		if id != lastID { // next part (video, then audio)
			lastID = id
			done++
		}
		overall := min(int((float64(min(done, parts-1))*100+pct)/float64(parts)), 99)
		if overall > last {
			last = overall
			s.progress(ctx, j.ID, "download", overall)
		}
	}
	if err := cmd.Wait(); err != nil {
		return "", fmt.Errorf("download failed: %s", stderr.last())
	}
	if file == "" || !exists(file) {
		return "", errors.New("download failed: yt-dlp produced no file")
	}
	return file, nil
}

// --- yt-dlp maintenance -----------------------------------------------------

var ytVersion struct {
	sync.Mutex
	v string
}

// YtDlpVersion returns the installed yt-dlp version ("" if it isn't installed).
func (s *Service) YtDlpVersion(ctx context.Context) string {
	ytVersion.Lock()
	defer ytVersion.Unlock()
	if ytVersion.v == "" {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if out, err := s.ytdlp(ctx, "--version").Output(); err == nil {
			ytVersion.v = strings.TrimSpace(string(out))
		}
	}
	return ytVersion.v
}

// UpdateYtDlp runs yt-dlp's self-update (works for the standalone binary).
func (s *Service) UpdateYtDlp(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	out, err := s.ytdlp(ctx, "-U").CombinedOutput()
	ytVersion.Lock()
	ytVersion.v = ""
	ytVersion.Unlock()
	msg := lastLine(out)
	s.Logf(ctx, slog.LevelInfo, "yt-dlp update", "result", msg)
	if err != nil {
		return msg, fmt.Errorf("yt-dlp update: %s", msg)
	}
	return msg, nil
}
