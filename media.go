package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	mediaPrefix        = "astra-media:"
	mediaUnavailable   = "[media no longer available]"
	mediaVersion       = "v2"
	mediaSegment       = 1190
	maxAudioSeconds    = 20 * 60
	maxAudioBytes      = 50 << 20
	mediaCacheLifetime = 7 * 24 * time.Hour
	audioBudgetSeconds = 1380
	audioOmittedNote   = "[Audio omitted to fit the combined audio limit.]"
)

type mediaRecord struct {
	Tool     string    `json:"tool"`
	Path     string    `json:"path"`
	Size     int64     `json:"size"`
	MTime    time.Time `json:"mtime"`
	SHA256   string    `json:"sha256"`
	Duration float64   `json:"duration"`
	Sound    bool      `json:"sound"`
	SoundEnd float64   `json:"sound_end"`
	Start    int       `json:"start"`
}

func (r *mediaRecord) soundEnd() float64 {
	if r.SoundEnd > 0 {
		return r.SoundEnd
	}
	return r.Duration
}

func (r *mediaRecord) key() string {
	return fmt.Sprintf("%s-%s-%d-%s", r.SHA256, r.Tool, r.Start, mediaVersion)
}

var (
	errMediaUnavailable = errors.New("media no longer available")
	mediaExec           = exec.CommandContext
	mediaMarkerPattern  = regexp.MustCompile(`astra-media:[0-9a-f]{32}`)
	privateFiles        = sync.OnceFunc(func() { syscall.Umask(0o077) })
)

func privateDir(env, fallback, name string) (string, error) {
	base := os.Getenv(env)
	if !filepath.IsAbs(base) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, fallback)
	}
	dir := filepath.Join(base, "claude-codex-proxy", name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return "", errors.New("media directory must be private")
	}
	return dir, nil
}

func mediaRecordDir() (string, error) {
	return privateDir("XDG_STATE_HOME", ".local/state", "media")
}

func mediaCacheDir() (string, error) {
	return privateDir("XDG_CACHE_HOME", ".cache", "expansions")
}

func openMedia(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errors.New("cannot open local media file")
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		f.Close()
		return nil, errors.New("expected a nonempty regular media file")
	}
	return f, nil
}

func mediaHash(f *os.File) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(f, 0, math.MaxInt64)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func runMedia(ctx context.Context, f *os.File, program string, args ...string) ([]byte, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	input := []string{"-v", "error", "-protocol_whitelist", "fd", "-format_whitelist", "wav,mp3,ogg,matroska,webm,mov,mp4,m4a,3gp,3g2,mj2,flac,aac,avi,mpegts", "-i", "fd:"}
	cmd := mediaExec(ctx, program, append(input, args...)...)
	cmd.Stdin = f
	data, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("%s could not read the local media: %w", program, err)
	}
	return data, nil
}

type mediaProbe struct {
	duration, soundEnd float64
	sound, video       bool
}

func seconds64(text string) float64 {
	value, _ := strconv.ParseFloat(text, 64)
	if value <= 0 || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0
	}
	return value
}

func probeMedia(ctx context.Context, f *os.File) (mediaProbe, error) {
	data, err := runMedia(ctx, f, "ffprobe", "-show_entries", "stream=index,codec_type,duration:stream_disposition=attached_pic:format=duration", "-of", "json")
	if err != nil {
		return mediaProbe{}, err
	}
	var out struct {
		Format struct {
			Duration string
		}
		Streams []struct {
			Index       int
			Type        string `json:"codec_type"`
			Duration    string `json:"duration"`
			Disposition struct {
				Attached int `json:"attached_pic"`
			}
		}
	}
	if json.Unmarshal(data, &out) != nil {
		return mediaProbe{}, errors.New("cannot read media streams")
	}
	var probe mediaProbe
	streams := map[int]bool{}
	for _, s := range out.Streams {
		switch {
		case s.Type == "audio":
			if !probe.sound {
				probe.soundEnd = seconds64(s.Duration)
			}
			probe.sound = true
		case s.Type == "video" && s.Disposition.Attached == 0:
			probe.video = true
		default:
			continue
		}
		streams[s.Index] = true
	}
	probe.duration = seconds64(out.Format.Duration)
	if probe.duration == 0 {
		probe.duration, err = packetDuration(ctx, f, streams)
	}
	return probe, err
}

func packetDuration(ctx context.Context, f *os.File, streams map[int]bool) (float64, error) {
	data, err := runMedia(ctx, f, "ffprobe", "-show_entries", "packet=stream_index,pts_time,duration_time", "-of", "json")
	if err != nil {
		return 0, err
	}
	var out struct {
		Packets []struct {
			Stream   int    `json:"stream_index"`
			PTS      string `json:"pts_time"`
			Duration string `json:"duration_time"`
		}
	}
	if json.Unmarshal(data, &out) != nil {
		return 0, errors.New("cannot read media packets")
	}
	first, last := math.Inf(1), math.Inf(-1)
	for _, p := range out.Packets {
		pts, err := strconv.ParseFloat(p.PTS, 64)
		if !streams[p.Stream] || err != nil {
			continue
		}
		duration, _ := strconv.ParseFloat(p.Duration, 64)
		first, last = math.Min(first, pts), math.Max(last, pts+duration)
	}
	if last <= first {
		return 0, errors.New("cannot determine media duration")
	}
	return last - first, nil
}

func markMedia(ctx context.Context, tool, path string, start int) (string, error) {
	if tool != "watch" && tool != "listen" {
		return "", errors.New("unknown media tool")
	}
	if start < 0 {
		return "", errors.New("start must be zero or more seconds")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	f, err := openMedia(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	probe, err := probeMedia(ctx, f)
	if err != nil {
		return "", err
	}
	if tool == "watch" && !probe.video {
		return "", errors.New("watch requires a video stream")
	}
	if tool == "listen" && !probe.sound {
		return "", errors.New("listen requires an audio stream")
	}
	if float64(start) >= probe.duration {
		return "", fmt.Errorf("start must be before the end of the media at %s", mediaClock(probe.duration))
	}
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	record := mediaRecord{Tool: tool, Path: path, Size: info.Size(), MTime: info.ModTime(), Duration: probe.duration, Sound: probe.sound, SoundEnd: probe.soundEnd, Start: start}
	if tool == "listen" && float64(start) >= record.soundEnd() {
		return "", fmt.Errorf("start must be before the end of the sound at %s", mediaClock(record.soundEnd()))
	}
	if record.SHA256, err = mediaHash(f); err != nil {
		return "", err
	}
	dir, err := mediaRecordDir()
	if err != nil {
		return "", err
	}
	var id [16]byte
	rand.Read(id[:])
	token := hex.EncodeToString(id[:])
	dst, err := os.OpenFile(filepath.Join(dir, token), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	if err := json.NewEncoder(dst).Encode(record); err != nil {
		dst.Close()
		return "", err
	}
	if err := dst.Close(); err != nil {
		return "", err
	}
	return mediaPrefix + token, nil
}

func loadMediaRecord(marker string) (*mediaRecord, error) {
	if loc := mediaMarkerPattern.FindStringIndex(marker); loc == nil || loc[0] != 0 || loc[1] != len(marker) {
		return nil, errMediaUnavailable
	}
	dir, err := mediaRecordDir()
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(dir, strings.TrimPrefix(marker, mediaPrefix)))
	var record mediaRecord
	if err != nil || json.Unmarshal(raw, &record) != nil || (record.Tool != "listen" && record.Tool != "watch") || len(record.SHA256) != 2*sha256.Size {
		return nil, errMediaUnavailable
	}
	return &record, nil
}

func expandMedia(ctx context.Context, marker string) ([]Object, error) {
	record, err := loadMediaRecord(marker)
	if err != nil {
		return nil, err
	}
	cache, err := mediaCacheDir()
	if err != nil {
		return nil, err
	}
	key := record.key()
	entry := filepath.Join(cache, key)
	if items, ok := record.loadExpansion(entry); ok {
		return items, nil
	}
	return shareExpansion(ctx, key, func(ctx context.Context) ([]Object, error) {
		return expandRecord(ctx, record, cache, key)
	})
}

func (r *mediaRecord) loadExpansion(entry string) ([]Object, bool) {
	data, err := os.ReadFile(filepath.Join(entry, "items.json"))
	var items []Object
	if err != nil || json.Unmarshal(data, &items) != nil {
		return nil, false
	}
	for _, item := range items {
		if item["type"] == "audio" {
			item["duration"] = r.soundEnd()
		}
	}
	now := time.Now()
	os.Chtimes(entry, now, now)
	return items, true
}

func cleanMediaCache(now time.Time) {
	dir, err := mediaCacheDir()
	if err != nil {
		return
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.IsDir() && now.Sub(info.ModTime()) > mediaCacheLifetime {
			os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
}

type mediaFlight struct {
	done    chan struct{}
	items   []Object
	err     error
	waiters int
	cancel  context.CancelFunc
}

var mediaFlights = struct {
	sync.Mutex
	runs map[string]*mediaFlight
}{runs: map[string]*mediaFlight{}}

func shareExpansion(ctx context.Context, key string, run func(context.Context) ([]Object, error)) ([]Object, error) {
	mediaFlights.Lock()
	f := mediaFlights.runs[key]
	if f == nil {
		runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		f = &mediaFlight{done: make(chan struct{}), cancel: cancel}
		mediaFlights.runs[key] = f
		go func() {
			items, err := run(runCtx)
			mediaFlights.Lock()
			f.items, f.err = items, err
			if mediaFlights.runs[key] == f {
				delete(mediaFlights.runs, key)
			}
			mediaFlights.Unlock()
			cancel()
			close(f.done)
		}()
	}
	f.waiters++
	mediaFlights.Unlock()
	select {
	case <-f.done:
		return f.items, f.err
	case <-ctx.Done():
		mediaFlights.Lock()
		f.waiters--
		if f.waiters == 0 {
			f.cancel()
			if mediaFlights.runs[key] == f {
				delete(mediaFlights.runs, key)
			}
		}
		mediaFlights.Unlock()
		return nil, ctx.Err()
	}
}

func expandRecord(ctx context.Context, record *mediaRecord, cache, key string) ([]Object, error) {
	entry := filepath.Join(cache, key)
	if items, ok := record.loadExpansion(entry); ok {
		return items, nil
	}
	tmp, err := os.MkdirTemp(cache, "."+key+"-")
	if err != nil {
		return nil, err
	}
	items, err := expandVerified(ctx, record, tmp)
	if err == nil {
		err = os.Rename(tmp, entry)
	}
	if err != nil {
		os.RemoveAll(tmp)
		if cached, ok := record.loadExpansion(entry); ok && ctx.Err() == nil {
			return cached, nil
		}
		return nil, err
	}
	return items, nil
}

func expandVerified(ctx context.Context, record *mediaRecord, dir string) ([]Object, error) {
	source, err := verifiedCopy(record, filepath.Join(dir, "source"))
	if err != nil {
		return nil, err
	}
	defer source.Close()
	return writeExpansion(ctx, source, record, dir)
}

func verifiedCopy(record *mediaRecord, path string) (*os.File, error) {
	f, err := openMedia(record.Path)
	if err != nil {
		return nil, errMediaUnavailable
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || info.Size() != record.Size {
		return nil, errMediaUnavailable
	}
	copied, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	if err := os.Remove(path); err != nil {
		copied.Close()
		return nil, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(copied, h), io.LimitReader(f, record.Size+1))
	if err == nil && (n != record.Size || hex.EncodeToString(h.Sum(nil)) != record.SHA256) {
		err = errMediaUnavailable
	}
	if err != nil {
		copied.Close()
		return nil, err
	}
	return copied, nil
}

func writeExpansion(ctx context.Context, f *os.File, record *mediaRecord, dir string) ([]Object, error) {
	var items []Object
	if record.Tool == "watch" {
		frames, err := videoFrames(ctx, f, record.Duration)
		if err != nil {
			return nil, err
		}
		items = frames
	}
	if end := record.soundEnd(); record.Sound && float64(record.Start) >= end {
		items = append(items, Object{"type": "note", "text": "No sound after " + mediaClock(end) + "."})
	} else if record.Sound {
		work := filepath.Join(dir, "audio")
		if err := os.Mkdir(work, 0700); err != nil {
			return nil, err
		}
		audio, err := audioParts(ctx, f, record, work)
		if err != nil {
			return nil, err
		}
		if err := os.RemoveAll(work); err != nil {
			return nil, err
		}
		items = append(items, audio...)
	}
	data, err := json.Marshal(items)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "items.json"), data, 0600); err != nil {
		return nil, err
	}
	var stored []Object
	if err := json.Unmarshal(data, &stored); err != nil {
		return nil, err
	}
	return stored, nil
}

func mediaData(kind, mime string, data []byte) Object {
	return Object{"type": kind, "url": "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)}
}

func mediaClock(seconds float64) string {
	whole := int(seconds)
	return fmt.Sprintf("%02d:%02d", whole/60, whole%60)
}

func audioParts(ctx context.Context, f *os.File, record *mediaRecord, dir string) ([]Object, error) {
	privateFiles()
	list := filepath.Join(dir, "parts.csv")
	_, err := runMedia(ctx, f, "ffmpeg", "-nostdin", "-ss", strconv.Itoa(record.Start), "-map", "0:a:0", "-map_metadata", "-1", "-ac", "1", "-c:a", "libmp3lame", "-b:a", "64k",
		"-f", "segment", "-segment_time", strconv.Itoa(mediaSegment), "-segment_format", "mp3", "-reset_timestamps", "1",
		"-segment_list", list, "-segment_list_type", "csv", filepath.Join(dir, "part-%03d.mp3"))
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(list)
	if err != nil {
		return nil, err
	}
	rows, err := csv.NewReader(bytes.NewReader(raw)).ReadAll()
	if err != nil || len(rows) == 0 {
		return nil, errors.New("could not encode audio")
	}
	var items []Object
	for i, row := range rows {
		if len(row) != 3 || filepath.Base(row[0]) != row[0] {
			return nil, errors.New("could not encode audio")
		}
		start, err := strconv.ParseFloat(row[1], 64)
		if err != nil {
			return nil, errors.New("could not encode audio")
		}
		data, seconds, err := verifiedAudio(ctx, filepath.Join(dir, row[0]))
		if err != nil {
			return nil, err
		}
		start += float64(record.Start)
		if len(rows) > 1 || record.Start > 0 {
			items = append(items, Object{"type": "text", "text": fmt.Sprintf("Audio part %d/%d, starts at %s", i+1, len(rows), mediaClock(start))})
		}
		audio := mediaData("audio", "audio/mpeg", data)
		audio["start"], audio["seconds"], audio["duration"] = start, seconds, record.soundEnd()
		items = append(items, audio)
	}
	return items, nil
}

func verifiedAudio(ctx context.Context, path string) ([]byte, float64, error) {
	f, err := openMedia(path)
	if err != nil {
		return nil, 0, errors.New("could not encode audio")
	}
	defer f.Close()
	probe, err := probeMedia(ctx, f)
	if err != nil {
		return nil, 0, err
	}
	if !probe.sound || probe.duration > maxAudioSeconds {
		return nil, 0, errors.New("encoded audio part exceeds the audio duration limit")
	}
	data, err := io.ReadAll(io.NewSectionReader(f, 0, maxAudioBytes+1))
	if err != nil {
		return nil, 0, err
	}
	if len(data) > maxAudioBytes {
		return nil, 0, errors.New("encoded audio part exceeds the audio size limit")
	}
	return data, probe.duration, nil
}

func videoFrames(ctx context.Context, f *os.File, duration float64) ([]Object, error) {
	interval := math.Max(0.5, duration/32)
	filter := fmt.Sprintf("fps=fps=1/%f:start_time=0:round=up,scale=w='min(960,iw)':h=-2", interval)
	data, err := runMedia(ctx, f, "ffmpeg", "-nostdin", "-map", "0:V:0", "-vf", filter, "-c:v", "mjpeg", "-q:v", "3", "-f", "image2pipe", "pipe:1")
	if err != nil {
		return nil, err
	}
	var items []Object
	for i := 0; len(data) > 0; i++ {
		end := bytes.Index(data, []byte{0xff, 0xd9})
		if end < 0 {
			return nil, errors.New("incomplete video frame")
		}
		at := strconv.FormatFloat(math.Round(float64(i)*interval*1000)/1000, 'f', -1, 64)
		items = append(items, Object{"type": "text", "text": "Video frame at " + at + " s"}, mediaData("image", "image/jpeg", data[:end+2]))
		data = data[end+2:]
	}
	if len(items) == 0 {
		return nil, errors.New("could not decode video frames")
	}
	return items, nil
}

func mediaMarkers(text []byte) [][]int {
	var spans [][]int
	for _, span := range mediaMarkerPattern.FindAllIndex(text, -1) {
		if end := span[1]; end == len(text) || !isAlnum(text[end]) {
			spans = append(spans, span)
		}
	}
	return spans
}

func isAlnum(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}

func replaceMarkers(text []byte, replace func(marker string) string) []byte {
	spans := mediaMarkers(text)
	if len(spans) == 0 {
		return text
	}
	var out []byte
	last := 0
	for _, span := range spans {
		out = append(append(out, text[last:span[0]]...), replace(string(text[span[0]:span[1]]))...)
		last = span[1]
	}
	return append(out, text[last:]...)
}

func redactMedia(item json.RawMessage) json.RawMessage {
	return replaceMarkers(item, func(string) string { return "[media reference omitted]" })
}

func mediaAttachments(call block, text string) []string {
	switch call.Name {
	case "mcp__astra-media__listen", "mcp__astra-media__watch", "REPL", "Poll":
	default:
		return nil
	}
	var markers []string
	for _, span := range mediaMarkers([]byte(text)) {
		if marker := text[span[0]:span[1]]; !slices.Contains(markers, marker) {
			markers = append(markers, marker)
		}
	}
	return markers
}

type audioBudget struct {
	recordings [][]float64
	keep       []int
	next       int
}

func rememberExpansions(expand mediaExpander) mediaExpander {
	if expand == nil {
		return nil
	}
	type expansion struct {
		items []Object
		err   error
	}
	seen := map[string]expansion{}
	return func(ctx context.Context, marker string) ([]Object, error) {
		if e, ok := seen[marker]; ok {
			return e.items, e.err
		}
		items, err := expand(ctx, marker)
		seen[marker] = expansion{items, err}
		return items, err
	}
}

func (b *audioBudget) fit(items []Object) ([]Object, string) {
	if b.keep == nil {
		var seconds []float64
		for _, item := range items {
			if item["type"] == "audio" {
				s, _ := item["seconds"].(float64)
				seconds = append(seconds, s)
			}
		}
		b.recordings = append(b.recordings, seconds)
		return items, ""
	}
	keep := b.keep[b.next]
	b.next++
	return omitAudio(items, keep)
}

func (b *audioBudget) allot() bool {
	total := 0.0
	for _, seconds := range b.recordings {
		for _, s := range seconds {
			total += s
		}
	}
	if total <= audioBudgetSeconds {
		return false
	}
	b.keep = allotAudio(b.recordings)
	return true
}

func allotAudio(recordings [][]float64) []int {
	keep := make([]int, len(recordings))
	left := float64(audioBudgetSeconds)
	for i := len(recordings) - 1; i >= 0; i-- {
		for _, s := range recordings[i] {
			if s > left {
				break
			}
			left -= s
			keep[i]++
		}
	}
	return keep
}

func omitAudio(items []Object, keep int) ([]Object, string) {
	var out []Object
	var first, omitted Object
	segment := 0
	for _, item := range items {
		if item["type"] != "audio" {
			out = append(out, item)
			continue
		}
		segment++
		if segment <= keep {
			if first == nil {
				first = item
			}
			out = append(out, item)
			continue
		}
		if len(out) > 0 && out[len(out)-1]["type"] == "text" {
			out = out[:len(out)-1]
		}
		if omitted == nil {
			omitted = item
			out = append(out, Object{"type": "text", "text": audioOmittedNote})
		}
	}
	if first == nil || omitted == nil {
		return out, ""
	}
	from, _ := first["start"].(float64)
	to, _ := omitted["start"].(float64)
	duration, _ := omitted["duration"].(float64)
	return out, fmt.Sprintf("Audio covers %s-%s of %s; call again with start=%d for a later part.", mediaClock(from), mediaClock(to), mediaClock(duration), int(to))
}
