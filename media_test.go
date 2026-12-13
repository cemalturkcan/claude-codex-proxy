package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image/jpeg"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func requireMedia(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed; this media test needs it", tool)
		}
	}
}

func mediaEnv(t *testing.T) (state, cache, runtime string) {
	t.Helper()
	state, cache, runtime = t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	return state, cache, runtime
}

func requireMediaEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"XDG_STATE_HOME", "XDG_CACHE_HOME"} {
		if !strings.HasPrefix(os.Getenv(name), os.TempDir()) {
			t.Fatalf("%s must point at a test directory; call mediaEnv first", name)
		}
	}
}

func mediaFixture(t *testing.T, name string, args ...string) string {
	t.Helper()
	requireMedia(t)
	path := filepath.Join(t.TempDir(), name)
	cmd := exec.Command("ffmpeg", append(append([]string{"-v", "error", "-nostdin"}, args...), path)...)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, output)
	}
	return path
}

func streamFixture(t *testing.T, name string, args ...string) string {
	t.Helper()
	requireMedia(t)
	path := filepath.Join(t.TempDir(), name)
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	var stderr bytes.Buffer
	cmd := exec.Command("ffmpeg", append(append([]string{"-v", "error", "-nostdin"}, args...), "pipe:1")...)
	cmd.Stdout, cmd.Stderr = out, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, stderr.String())
	}
	return path
}

func toneFixture(t *testing.T, seconds int) string {
	t.Helper()
	return mediaFixture(t, "tone.wav", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=8000:duration="+strconv.Itoa(seconds), "-c:a", "pcm_u8")
}

func fileHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func mark(t *testing.T, tool, path string) string {
	t.Helper()
	return markFrom(t, tool, path, 0)
}

func expanded(t *testing.T, marker string) []Object {
	t.Helper()
	items, err := expandMedia(t.Context(), marker)
	if err != nil {
		t.Fatal(err)
	}
	return items
}

func itemTypes(items []Object) []string {
	var types []string
	for _, item := range items {
		types = append(types, item["type"].(string))
	}
	return types
}

func itemLabels(items []Object) []string {
	var labels []string
	for _, item := range items {
		if item["type"] == "text" {
			labels = append(labels, item["text"].(string))
		}
	}
	return labels
}

func itemsOf(items []Object, kind string) []Object {
	var out []Object
	for _, item := range items {
		if item["type"] == kind {
			out = append(out, item)
		}
	}
	return out
}

func itemData(t *testing.T, item Object) []byte {
	t.Helper()
	url := item["url"].(string)
	data, err := base64.StdEncoding.DecodeString(url[strings.Index(url, ",")+1:])
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func audioSeconds(t *testing.T, item Object) float64 {
	t.Helper()
	decode := exec.Command("ffmpeg", "-v", "error", "-i", "pipe:0", "-ar", "8000", "-ac", "1", "-f", "s16le", "pipe:1")
	decode.Stdin = bytes.NewReader(itemData(t, item))
	samples, err := decode.Output()
	if err != nil {
		t.Fatal(err)
	}
	return float64(len(samples)) / 16000
}

func audioStream(t *testing.T, item Object) (codec string, channels int, bitRate float64) {
	t.Helper()
	probe := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_name,channels,bit_rate", "-of", "json", "-i", "pipe:0")
	probe.Stdin = bytes.NewReader(itemData(t, item))
	data, err := probe.Output()
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Streams []struct {
			Codec    string  `json:"codec_name"`
			Channels int     `json:"channels"`
			BitRate  float64 `json:"bit_rate,string"`
		}
	}
	if json.Unmarshal(data, &out) != nil || len(out.Streams) != 1 {
		t.Fatalf("probe: %s", data)
	}
	return out.Streams[0].Codec, out.Streams[0].Channels, out.Streams[0].BitRate
}

func mediaRequest(t *testing.T, name, path string) (string, bool) {
	t.Helper()
	return mediaCall(t, name, Object{"path": path})
}

func mediaCall(t *testing.T, name string, arguments Object) (string, bool) {
	t.Helper()
	requireMediaEnv(t)
	var in, out bytes.Buffer
	encode := json.NewEncoder(&in)
	for _, req := range []Object{
		{"jsonrpc": "2.0", "id": "init", "method": "initialize", "params": Object{"protocolVersion": "2025-11-25"}},
		{"jsonrpc": "2.0", "method": "notifications/initialized"},
		{"jsonrpc": "2.0", "id": 2, "method": "tools/list"},
		{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": Object{"name": name, "arguments": arguments}},
	} {
		if err := encode.Encode(req); err != nil {
			t.Fatal(err)
		}
	}
	if err := serveMCP(&in, &out); err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(&out)
	var init struct {
		ID     string
		Result struct{ ServerInfo struct{ Name string } }
	}
	if err := dec.Decode(&init); err != nil || init.ID != "init" || init.Result.ServerInfo.Name != "astra-media" {
		t.Fatalf("initialize: %v %+v", err, init)
	}
	var list struct {
		ID     int
		Result struct{ Tools []struct{ Name string } }
	}
	if err := dec.Decode(&list); err != nil || list.ID != 2 || len(list.Result.Tools) != 2 || list.Result.Tools[0].Name != "listen" || list.Result.Tools[1].Name != "watch" {
		t.Fatalf("tools/list: %v %+v", err, list)
	}
	var call struct {
		ID     int
		Result struct {
			Content []struct{ Text string }
			IsError bool
		}
	}
	if err := dec.Decode(&call); err != nil || call.ID != 3 || len(call.Result.Content) != 1 {
		t.Fatalf("tools/call: %v", err)
	}
	if err := dec.Decode(&call); err != io.EOF {
		t.Fatal("unexpected extra response")
	}
	return call.Result.Content[0].Text, call.Result.IsError
}

func TestMCPListenResultStartsWithMarkerLine(t *testing.T) {
	mediaEnv(t)
	path := mediaFixture(t, "tone.mp3", "-f", "lavfi", "-i", "sine=duration=0.5")
	text, failed := mediaRequest(t, "listen", path)
	marker, _, found := strings.Cut(text, "\n")
	if failed || !found || !mediaMarkerPattern.MatchString(marker) || len(marker) != len(mediaPrefix)+32 {
		t.Fatalf("result %q", text)
	}
}

func TestMCPListenResultSaysOnlyAstraCanUseTheReference(t *testing.T) {
	mediaEnv(t)
	text, _ := mediaRequest(t, "listen", toneFixture(t, 1))
	if !strings.HasSuffix(text, "\nOnly GPT-6.3 Astra can hear or see this reference; other models receive only this text.") {
		t.Fatalf("result %q", text)
	}
}

func toolDescription(t *testing.T, name string) string {
	t.Helper()
	result, _ := mediaRPC("tools/list", mediaRequestParams{})
	for _, tool := range result["tools"].([]Object) {
		if tool["name"] == name {
			return tool["description"].(string)
		}
	}
	t.Fatalf("no %s tool", name)
	return ""
}

func TestListenDescriptionSaysOnlyAstraCanHear(t *testing.T) {
	if got := toolDescription(t, "listen"); !strings.Contains(got, "Only Astra can hear it") {
		t.Fatal(got)
	}
}

func TestWatchDescriptionSaysOnlyAstraCanSeeAndHear(t *testing.T) {
	if got := toolDescription(t, "watch"); !strings.Contains(got, "Only Astra can see and hear it") {
		t.Fatal(got)
	}
}

func TestListenWAV(t *testing.T) {
	mediaEnv(t)
	items := expanded(t, mark(t, "listen", toneFixture(t, 1)))
	if got := strings.Join(itemTypes(items), ","); got != "audio" {
		t.Fatal(got)
	}
}

func TestListenMP3(t *testing.T) {
	mediaEnv(t)
	items := expanded(t, mark(t, "listen", mediaFixture(t, "tone.mp3", "-f", "lavfi", "-i", "sine=duration=0.5")))
	if got := strings.Join(itemTypes(items), ","); got != "audio" {
		t.Fatal(got)
	}
}

func TestListenVideoWithSoundGivesOnlyAudio(t *testing.T) {
	mediaEnv(t)
	path := mediaFixture(t, "clip.mp4", "-f", "lavfi", "-i", "testsrc2=size=32x24:rate=5:duration=1", "-f", "lavfi", "-i", "sine=sample_rate=8000:duration=1", "-c:v", "mpeg4")
	if got := strings.Join(itemTypes(expanded(t, mark(t, "listen", path))), ","); got != "audio" {
		t.Fatal(got)
	}
}

func TestListenEncodesMonoMP3At64k(t *testing.T) {
	mediaEnv(t)
	items := expanded(t, mark(t, "listen", mediaFixture(t, "stereo.wav", "-f", "lavfi", "-i", "sine=sample_rate=44100:duration=2", "-ac", "2")))
	codec, channels, rate := audioStream(t, items[0])
	if codec != "mp3" || channels != 1 || rate != 64000 {
		t.Fatalf("%s %d %v", codec, channels, rate)
	}
}

func TestListenTwentyMinutesSplitsIntoLabelledParts(t *testing.T) {
	mediaEnv(t)
	items := expanded(t, mark(t, "listen", toneFixture(t, 1200)))
	if got := strings.Join(itemLabels(items), "|"); got != "Audio part 1/2, starts at 00:00|Audio part 2/2, starts at 19:50" {
		t.Fatal(got)
	}
}

func TestListenTwentyMinutesPartsFitTheAudioLimit(t *testing.T) {
	mediaEnv(t)
	for _, audio := range itemsOf(expanded(t, mark(t, "listen", toneFixture(t, 1200))), "audio") {
		if seconds := audioSeconds(t, audio); seconds > 20*60 || seconds <= 0 {
			t.Fatalf("part of %v s", seconds)
		}
	}
}

func TestListenTwentyOneMinutesPartsFitTheAudioLimit(t *testing.T) {
	mediaEnv(t)
	for _, audio := range itemsOf(expanded(t, mark(t, "listen", toneFixture(t, 1260))), "audio") {
		if seconds := audioSeconds(t, audio); seconds > 20*60 || seconds <= 0 {
			t.Fatalf("part of %v s", seconds)
		}
	}
}

func TestListenTwentyOneMinutesKeepsAllSound(t *testing.T) {
	mediaEnv(t)
	total := 0.0
	for _, audio := range itemsOf(expanded(t, mark(t, "listen", toneFixture(t, 1260))), "audio") {
		total += audioSeconds(t, audio)
	}
	if math.Abs(total-1260) > 1 {
		t.Fatalf("parts hold %v s", total)
	}
}

func TestWatchVideoWithSoundPutsSoundAfterFrames(t *testing.T) {
	mediaEnv(t)
	path := mediaFixture(t, "clip.mp4", "-f", "lavfi", "-i", "testsrc2=size=64x48:rate=10:duration=2", "-f", "lavfi", "-i", "sine=sample_rate=8000:duration=2", "-c:v", "mpeg4")
	if got := strings.Join(itemTypes(expanded(t, mark(t, "watch", path))), ","); got != "text,image,text,image,text,image,text,image,audio" {
		t.Fatal(got)
	}
}

func TestWatchSilentVideoHasNoSound(t *testing.T) {
	mediaEnv(t)
	path := mediaFixture(t, "clip.mp4", "-f", "lavfi", "-i", "testsrc2=size=64x48:rate=10:duration=2", "-c:v", "mpeg4")
	if audio := itemsOf(expanded(t, mark(t, "watch", path)), "audio"); len(audio) != 0 {
		t.Fatal("silent video produced sound")
	}
}

func TestWatchFramesAreJPEG(t *testing.T) {
	mediaEnv(t)
	path := mediaFixture(t, "clip.mp4", "-f", "lavfi", "-i", "testsrc2=size=64x48:rate=10:duration=1", "-c:v", "mpeg4")
	for _, image := range itemsOf(expanded(t, mark(t, "watch", path)), "image") {
		if _, err := jpeg.Decode(bytes.NewReader(itemData(t, image))); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWatchLabelsFramesEveryHalfSecond(t *testing.T) {
	mediaEnv(t)
	path := mediaFixture(t, "clip.mp4", "-f", "lavfi", "-i", "testsrc2=size=32x24:rate=10:duration=2", "-c:v", "mpeg4")
	if got := strings.Join(itemLabels(expanded(t, mark(t, "watch", path))), "|"); got != "Video frame at 0 s|Video frame at 0.5 s|Video frame at 1 s|Video frame at 1.5 s" {
		t.Fatal(got)
	}
}

func TestWatchTakesThirtyTwoFramesOfLongVideo(t *testing.T) {
	mediaEnv(t)
	path := mediaFixture(t, "long.mp4", "-f", "lavfi", "-i", "testsrc2=size=16x16:rate=2:duration=64", "-c:v", "mpeg4")
	if images := itemsOf(expanded(t, mark(t, "watch", path)), "image"); len(images) != 32 {
		t.Fatalf("%d frames", len(images))
	}
}

func TestWatchScalesWideFramesTo960(t *testing.T) {
	mediaEnv(t)
	path := mediaFixture(t, "wide.mp4", "-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=1:duration=1", "-c:v", "mpeg4")
	frame, err := jpeg.DecodeConfig(bytes.NewReader(itemData(t, itemsOf(expanded(t, mark(t, "watch", path)), "image")[0])))
	if err != nil || frame.Width != 960 {
		t.Fatalf("%v %d", err, frame.Width)
	}
}

func TestWatchVariableFrameRateLabelsFixedTimes(t *testing.T) {
	mediaEnv(t)
	path := mediaFixture(t, "vfr.mkv", "-f", "lavfi", "-i", "testsrc2=size=32x24:rate=10:duration=4", "-vf", "select='not(between(t,1,2.5))'", "-fps_mode", "vfr", "-c:v", "mpeg4")
	labels := itemLabels(expanded(t, mark(t, "watch", path)))
	if len(labels) != 8 || labels[3] != "Video frame at 1.5 s" {
		t.Fatal(labels)
	}
}

func TestWatchKeepsSoundLongerThanVideo(t *testing.T) {
	mediaEnv(t)
	path := mediaFixture(t, "clip.mkv", "-f", "lavfi", "-i", "testsrc2=size=32x24:rate=10:duration=2", "-f", "lavfi", "-i", "sine=sample_rate=8000:duration=4", "-c:v", "mpeg4", "-c:a", "pcm_s16le")
	if seconds := audioSeconds(t, itemsOf(expanded(t, mark(t, "watch", path)), "audio")[0]); seconds < 3.9 {
		t.Fatalf("sound of %v s", seconds)
	}
}

func TestWatchAcceptsVideoOverTwentyMinutesWithSound(t *testing.T) {
	mediaEnv(t)
	path := mediaFixture(t, "long.mkv", "-f", "lavfi", "-i", "testsrc2=size=16x16:rate=1:duration=1260", "-f", "lavfi", "-i", "sine=sample_rate=8000:duration=1260", "-c:v", "mpeg4", "-c:a", "pcm_u8")
	if audio := itemsOf(expanded(t, mark(t, "watch", path)), "audio"); len(audio) != 2 {
		t.Fatalf("%d audio parts", len(audio))
	}
}

func TestStreamWrittenWebMDurationFromPackets(t *testing.T) {
	mediaEnv(t)
	path := streamFixture(t, "stream.webm", "-f", "lavfi", "-i", "testsrc2=size=32x24:rate=10:duration=3", "-f", "lavfi", "-i", "sine=sample_rate=8000:duration=3", "-c:v", "libvpx", "-c:a", "libopus", "-f", "webm")
	record, err := loadMediaRecord(mark(t, "watch", path))
	if err != nil || math.Abs(record.Duration-3) > 0.1 {
		t.Fatalf("%v %+v", err, record)
	}
}

func TestMediaRecordFields(t *testing.T) {
	mediaEnv(t)
	path := toneFixture(t, 1)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	record, err := loadMediaRecord(mark(t, "listen", path))
	want := mediaRecord{Tool: "listen", Path: path, Size: info.Size(), MTime: info.ModTime(), SHA256: fileHash(data), Duration: record.Duration, Sound: true, SoundEnd: 1}
	if err != nil || !record.MTime.Equal(want.MTime) || record.Duration != 1 {
		t.Fatalf("%v %+v", err, record)
	}
	record.MTime = want.MTime
	if *record != want {
		t.Fatalf("%+v", record)
	}
}

func TestMediaRecordIsPrivateInStateDir(t *testing.T) {
	state, _, _ := mediaEnv(t)
	marker := mark(t, "listen", toneFixture(t, 1))
	dir := filepath.Join(state, "claude-codex-proxy", "media")
	file, err := os.Stat(filepath.Join(dir, strings.TrimPrefix(marker, mediaPrefix)))
	folder, dirErr := os.Stat(dir)
	if err != nil || dirErr != nil || file.Mode().Perm() != 0600 || folder.Mode().Perm() != 0700 {
		t.Fatal(err, dirErr)
	}
}

func TestExpansionCacheIsPrivateInCacheDir(t *testing.T) {
	_, cache, _ := mediaEnv(t)
	path := toneFixture(t, 1)
	data, _ := os.ReadFile(path)
	expanded(t, mark(t, "listen", path))
	entry := filepath.Join(cache, "claude-codex-proxy", "expansions", (&mediaRecord{SHA256: fileHash(data), Tool: "listen"}).key())
	folder, dirErr := os.Stat(entry)
	file, err := os.Stat(filepath.Join(entry, "items.json"))
	if err != nil || dirErr != nil || file.Mode().Perm() != 0600 || folder.Mode().Perm() != 0700 {
		t.Fatal(err, dirErr)
	}
}

func TestMediaLeavesRuntimeDirEmpty(t *testing.T) {
	_, _, runtime := mediaEnv(t)
	expanded(t, mark(t, "watch", mediaFixture(t, "clip.mp4", "-f", "lavfi", "-i", "testsrc2=size=32x24:rate=10:duration=1", "-f", "lavfi", "-i", "sine=sample_rate=8000:duration=1", "-c:v", "mpeg4")))
	if entries, err := os.ReadDir(runtime); err != nil || len(entries) != 0 {
		t.Fatal(err, entries)
	}
}

func TestMarkerWithoutRecordIsUnavailable(t *testing.T) {
	mediaEnv(t)
	if _, err := expandMedia(t.Context(), mediaPrefix+strings.Repeat("0", 32)); err != errMediaUnavailable {
		t.Fatal(err)
	}
}

func TestMediaRejectsPlaylist(t *testing.T) {
	mediaEnv(t)
	requireMedia(t)
	path := filepath.Join(t.TempDir(), "audio.mp3")
	if err := os.WriteFile(path, []byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\npart.ts\n#EXT-X-ENDLIST\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, failed := mediaRequest(t, "listen", path); !failed {
		t.Fatal("accepted playlist")
	}
}

func TestMediaRejectsInvalidContent(t *testing.T) {
	mediaEnv(t)
	requireMedia(t)
	path := filepath.Join(t.TempDir(), "invalid.mp4")
	if err := os.WriteFile(path, []byte("not a video"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, failed := mediaRequest(t, "watch", path); !failed {
		t.Fatal("accepted invalid content")
	}
}

func TestMediaRejectsAudioOnlyWatch(t *testing.T) {
	mediaEnv(t)
	path := mediaFixture(t, "tone.mp3", "-f", "lavfi", "-i", "sine=duration=0.2")
	if _, failed := mediaRequest(t, "watch", path); !failed {
		t.Fatal("expected missing video error")
	}
}

func TestMediaRejectsMalformedArguments(t *testing.T) {
	in := strings.NewReader(`{"jsonrpc":"2.0","id":17,"method":"tools/call","params":{"name":"listen","arguments":{"path":14}}}`)
	var out bytes.Buffer
	if err := serveMCP(in, &out); err != nil {
		t.Fatal(err)
	}
	var reply struct {
		ID    int
		Error struct{ Code int }
	}
	if err := json.NewDecoder(&out).Decode(&reply); err != nil || reply.ID != 17 || reply.Error.Code != -32602 {
		t.Fatalf("invalid params: %+v %v", reply, err)
	}
}

func TestIntermediateAudioFilesArePrivate(t *testing.T) {
	mediaEnv(t)
	marker := mark(t, "listen", toneFixture(t, 1))
	base, err := mediaCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	orig := mediaExec
	t.Cleanup(func() { mediaExec = orig })
	var modes []string
	mediaExec = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		if name == "ffprobe" {
			filepath.WalkDir(base, func(path string, d os.DirEntry, err error) error {
				if info, statErr := d.Info(); err == nil && statErr == nil && !d.IsDir() && info.Mode().Perm() != 0600 {
					modes = append(modes, fmt.Sprintf("%s %o", d.Name(), info.Mode().Perm()))
				}
				return nil
			})
		}
		return orig(ctx, name, args...)
	}
	expanded(t, marker)
	if len(modes) > 0 {
		t.Fatal(modes)
	}
}

func TestMediaDirectoryOpenToOthersIsRefused(t *testing.T) {
	state, _, _ := mediaEnv(t)
	dir := filepath.Join(state, "claude-codex-proxy", "media")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := mediaRecordDir(); err == nil {
		t.Fatal("a media directory readable by others was used")
	}
}

func TestListenOnADirectoryAsksForARegularFile(t *testing.T) {
	mediaEnv(t)
	requireMedia(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "entry"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if text, _ := mediaRequest(t, "listen", dir); !strings.Contains(text, "regular media file") {
		t.Fatal(text)
	}
}

func TestListenRefusesAFormatOutsideTheWhitelist(t *testing.T) {
	mediaEnv(t)
	path := mediaFixture(t, "tone.aiff", "-f", "lavfi", "-i", "sine=duration=1")
	if _, failed := mediaRequest(t, "listen", path); !failed {
		t.Fatal("accepted an AIFF file")
	}
}

func TestListenRefusesAVideoWithoutSound(t *testing.T) {
	mediaEnv(t)
	path := mediaFixture(t, "silent.mp4", "-f", "lavfi", "-i", "testsrc=duration=1:size=64x64:rate=5", "-pix_fmt", "yuv420p")
	if _, failed := mediaRequest(t, "listen", path); !failed {
		t.Fatal("listen accepted a video without sound")
	}
}

func TestEncodedPartLongerThanTwentyMinutesIsRefused(t *testing.T) {
	path := mediaFixture(t, "long.mp3", "-f", "lavfi", "-i", "anullsrc=r=8000:cl=mono", "-t", "1205", "-c:a", "libmp3lame", "-b:a", "8k")
	if _, _, err := verifiedAudio(t.Context(), path); err == nil {
		t.Fatal("accepted a part over the duration limit")
	}
}

func TestEncodedPartOverFiftyMegabytesIsRefused(t *testing.T) {
	path := mediaFixture(t, "big.wav", "-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo", "-t", "280", "-c:a", "pcm_s16le")
	if _, _, err := verifiedAudio(t.Context(), path); err == nil {
		t.Fatal("accepted a part over the size limit")
	}
}

func TestRecordForAnotherToolIsUnavailable(t *testing.T) {
	mediaEnv(t)
	marker := mark(t, "listen", toneFixture(t, 1))
	dir, err := mediaRecordDir()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, strings.TrimPrefix(marker, mediaPrefix))
	var record map[string]any
	raw, _ := os.ReadFile(path)
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	record["tool"] = "speak"
	raw, _ = json.Marshal(record)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := expandMedia(t.Context(), marker); err != errMediaUnavailable {
		t.Fatal(err)
	}
}
