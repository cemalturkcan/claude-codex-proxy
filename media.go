package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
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
	"strings"
	"syscall"
)

const mediaPrefix = "astra-media:"

type mediaRef struct {
	Tool     string
	Path     string
	Hash     [sha256.Size]byte
	Duration float64
	Sound    bool
}

func mediaDirectory() (string, error) {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		var err error
		dir, err = os.UserCacheDir()
		if err != nil {
			return "", err
		}
	}
	dir = filepath.Join(dir, "claude-codex-proxy", "media")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return "", errors.New("media directory must be private")
	}
	return dir, nil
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

func mediaHash(f *os.File) ([sha256.Size]byte, error) {
	var hash [sha256.Size]byte
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(f, 0, math.MaxInt64)); err != nil {
		return hash, err
	}
	h.Sum(hash[:0])
	return hash, nil
}

func runMedia(ctx context.Context, f *os.File, program string, args ...string) ([]byte, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	input := []string{"-v", "error", "-protocol_whitelist", "fd", "-format_whitelist", "wav,mp3,ogg,matroska,webm,mov,mp4,m4a,3gp,3g2,mj2,flac,aac,avi,mpegts", "-i", "fd:"}
	cmd := exec.CommandContext(ctx, program, append(input, args...)...)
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

func markMedia(ctx context.Context, tool, path string) (string, error) {
	if tool != "watch" && tool != "listen" {
		return "", errors.New("unknown media tool")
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
	data, err := runMedia(ctx, f, "ffprobe", "-show_entries", "stream=codec_type:stream_disposition=attached_pic:format=duration", "-of", "json")
	if err != nil {
		return "", err
	}
	var probe struct {
		Format struct {
			Duration float64 `json:"duration,string"`
		}
		Streams []struct {
			Type        string `json:"codec_type"`
			Disposition struct {
				Attached int `json:"attached_pic"`
			}
		}
	}
	if json.Unmarshal(data, &probe) != nil || probe.Format.Duration <= 0 {
		return "", errors.New("cannot determine media duration")
	}
	ref := mediaRef{Tool: tool, Path: path, Duration: probe.Format.Duration}
	video := false
	for _, s := range probe.Streams {
		if s.Type == "audio" {
			ref.Sound = true
		}
		if s.Type == "video" && s.Disposition.Attached == 0 {
			video = true
		}
	}
	if tool == "watch" && !video {
		return "", errors.New("watch requires a video stream")
	}
	if tool == "listen" && !ref.Sound {
		return "", errors.New("listen requires an audio stream")
	}
	if ref.Sound && ref.Duration > 20*60 {
		return "", errors.New("audio recordings must be no longer than 20 minutes")
	}
	ref.Hash, err = mediaHash(f)
	if err != nil {
		return "", err
	}
	dir, err := mediaDirectory()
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
	if err := json.NewEncoder(dst).Encode(ref); err != nil {
		dst.Close()
		return "", err
	}
	if err := dst.Close(); err != nil {
		return "", err
	}
	return mediaPrefix + token, nil
}

func reference(toolName, marker string) (*mediaRef, error) {
	tool, ok := strings.CutPrefix(toolName, "mcp__astra-media__")
	if !ok || (tool != "watch" && tool != "listen") || !strings.HasPrefix(strings.TrimSpace(marker), mediaPrefix) {
		return nil, nil
	}
	ref, err := loadMediaRef(marker)
	if err != nil {
		return nil, err
	}
	if ref.Tool != tool {
		return nil, invalidMedia
	}
	return ref, nil
}

var invalidMedia = errors.New("invalid or expired Astra media reference")

func loadMediaRef(marker string) (*mediaRef, error) {
	token := strings.TrimPrefix(strings.TrimSpace(marker), mediaPrefix)
	if len(token) != 32 {
		return nil, invalidMedia
	}
	if _, err := hex.DecodeString(token); err != nil {
		return nil, invalidMedia
	}
	dir, err := mediaDirectory()
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(dir, token))
	var ref mediaRef
	if err != nil || json.Unmarshal(raw, &ref) != nil {
		return nil, invalidMedia
	}
	return &ref, nil
}

func expandMedia(ctx context.Context, toolName, marker string) ([]Object, error) {
	ref, err := reference(toolName, marker)
	if err != nil || ref == nil {
		return nil, err
	}
	f, err := openMedia(ref.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	hash, err := mediaHash(f)
	if err != nil || hash != ref.Hash {
		return nil, errors.New("media file changed since the tool call")
	}
	var items []Object
	if ref.Tool == "watch" {
		items, err = videoFrames(ctx, f, ref.Duration)
		if err != nil {
			return nil, err
		}
	}
	if ref.Sound {
		audio, err := runMedia(ctx, f, "ffmpeg", "-nostdin", "-map", "0:a:0", "-map_metadata", "-1", "-ac", "2", "-b:a", "192k", "-f", "mp3", "pipe:1")
		if err != nil {
			return nil, err
		}
		if len(audio) == 0 {
			return nil, errors.New("could not decode audio")
		}
		items = append(items, mediaData("audio", "audio/mpeg", audio))
	}
	return items, nil
}

func mediaData(kind, mime string, data []byte) Object {
	return Object{"type": kind, "url": "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)}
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
		stamp := fmt.Sprintf("Video frame at %.3fs", float64(i)*interval)
		items = append(items, Object{"type": "text", "text": stamp}, mediaData("image", "image/jpeg", data[:end+2]))
		data = data[end+2:]
	}
	if len(items) == 0 {
		return nil, errors.New("could not decode video frames")
	}
	return items, nil
}

type mediaAttachment struct {
	name, marker string
	err          error
}

var mediaMarker = regexp.MustCompile(mediaPrefix + `[[:alnum:]_-]+`)
var replMediaCall = regexp.MustCompile(`(?s)//[^\n]*|/\*.*?\*/|"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|\x60(?:\\.|[^\x60\\])*\x60|` +
	`\bglobalThis\s*\[\s*["'](mcp__astra-media__(?:listen|watch))["']\s*\]\s*\(`)
var replLog = regexp.MustCompile(`(?s)<log>(.*?)</log>`)

func redactMedia(text string) string {
	if !strings.Contains(text, mediaPrefix) {
		return text
	}
	return mediaMarker.ReplaceAllString(text, "[media reference omitted]")
}

func mediaAttachments(call block, text string) []mediaAttachment {
	switch call.Name {
	case "mcp__astra-media__listen", "mcp__astra-media__watch":
		return []mediaAttachment{{name: call.Name, marker: text}}
	case "REPL":
	default:
		return nil
	}
	var script struct{ Code string }
	if !strings.HasPrefix(strings.TrimSpace(text), "<repl-output>") || !strings.Contains(text, mediaPrefix) || json.Unmarshal(call.Input, &script) != nil {
		return nil
	}
	tools := map[string]bool{}
	for _, match := range replMediaCall.FindAllStringSubmatch(script.Code, -1) {
		if match[1] != "" {
			tools[match[1]] = true
		}
	}
	if len(tools) == 0 {
		return nil
	}
	var items []mediaAttachment
	for _, log := range replLog.FindAllStringSubmatch(text, -1) {
		body := strings.TrimSpace(log[1])
		for _, marker := range loggedMarkers(body) {
			ref, err := loadMediaRef(marker)
			if err != nil {
				items = append(items, mediaAttachment{marker: marker, err: err})
				continue
			}
			name := "mcp__astra-media__" + ref.Tool
			if tools[name] {
				items = append(items, mediaAttachment{name: name, marker: marker})
			}
		}
	}
	return items
}

func loggedMarkers(body string) []string {
	var markers []string
	if strings.HasPrefix(body, "[") {
		if json.Unmarshal([]byte(body), &markers) != nil {
			return nil
		}
	} else {
		markers = strings.Fields(body)
	}
	for _, marker := range markers {
		if !strings.HasPrefix(marker, mediaPrefix) {
			return nil
		}
	}
	return markers
}
