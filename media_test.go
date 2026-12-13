package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image/jpeg"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func mediaFixture(t *testing.T, name string, args ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	cmd := exec.Command("ffmpeg", append(append([]string{"-v", "error", "-nostdin"}, args...), path)...)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, output)
	}
	return path
}

func mediaRequest(t *testing.T, name, path string) (string, bool) {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	var in, out bytes.Buffer
	encode := json.NewEncoder(&in)
	for _, req := range []Object{
		{"jsonrpc": "2.0", "id": "init", "method": "initialize", "params": Object{"protocolVersion": "2025-11-25"}},
		{"jsonrpc": "2.0", "method": "notifications/initialized"},
		{"jsonrpc": "2.0", "id": 2, "method": "tools/list"},
		{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": Object{"name": name, "arguments": Object{"path": path}}},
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

func mediaItems(t *testing.T, name, path string) []Object {
	t.Helper()
	marker, failed := mediaRequest(t, name, path)
	if failed {
		t.Fatalf("tool failed: %s", marker)
	}
	if strings.Contains(marker, path) {
		t.Fatal("path leaked in marker")
	}
	items, err := expandMedia(t.Context(), "mcp__astra-media__"+name, marker)
	if err != nil {
		t.Fatal(err)
	}
	return items
}

func TestListenMP3(t *testing.T) {
	items := mediaItems(t, "listen", mediaFixture(t, "tone.mp3", "-f", "lavfi", "-i", "sine=duration=0.5"))
	if len(items) != 1 || items[0]["type"] != "audio" || !strings.HasPrefix(items[0]["url"].(string), "data:audio/mpeg;base64,") {
		t.Fatal("expected MP3 audio")
	}
}

func TestWatchVideo(t *testing.T) {
	for _, name := range []string{"silent", "sound"} {
		t.Run(name, func(t *testing.T) {
			args := []string{"-f", "lavfi", "-i", "testsrc2=size=128x96:rate=10:duration=2"}
			if name == "sound" {
				args = append(args, "-f", "lavfi", "-i", "sine=duration=2")
			}
			items := mediaItems(t, "watch", mediaFixture(t, "test.mp4", append(args, "-c:v", "mpeg4")...))
			images, audios := 0, 0
			for i, item := range items {
				switch item["type"] {
				case "image":
					if i == 0 || items[i-1]["type"] != "text" || !strings.Contains(items[i-1]["text"].(string), "s") {
						t.Fatal("missing timestamp")
					}
					raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(item["url"].(string), "data:image/jpeg;base64,"))
					if err != nil {
						t.Fatal(err)
					}
					if _, err := jpeg.Decode(bytes.NewReader(raw)); err != nil {
						t.Fatal(err)
					}
					images++
				case "audio":
					audios++
				}
			}
			if images < 2 || (name == "sound") != (audios == 1) {
				t.Fatalf("images=%d audio=%d", images, audios)
			}
		})
	}
}

func TestMediaRejectsPlaylist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audio.mp3")
	if err := os.WriteFile(path, []byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\npart.ts\n#EXT-X-ENDLIST\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, failed := mediaRequest(t, "listen", path); !failed {
		t.Fatal("accepted playlist")
	}
}

func TestMediaRejectsChangedFile(t *testing.T) {
	path := mediaFixture(t, "tone.mp3", "-f", "lavfi", "-i", "sine=duration=0.5")
	marker, failed := mediaRequest(t, "listen", path)
	if failed {
		t.Fatal(marker)
	}
	if err := os.WriteFile(path, []byte("replaced"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := expandMedia(t.Context(), "mcp__astra-media__listen", marker); err == nil {
		t.Fatal("accepted modified media")
	}
}

func TestMediaRejectsWrongTool(t *testing.T) {
	marker, failed := mediaRequest(t, "listen", mediaFixture(t, "tone.mp3", "-f", "lavfi", "-i", "sine=duration=0.5"))
	if failed {
		t.Fatal(marker)
	}
	if items, err := expandMedia(t.Context(), "mcp__other__listen", marker); items != nil || err != nil {
		t.Fatal("unrelated tool should be ignored")
	}
	if items, err := expandMedia(t.Context(), "mcp__astra-media__watch", marker); items != nil || err == nil {
		t.Fatal("wrong marker type accepted")
	}
}

func TestMediaIgnoresPathInText(t *testing.T) {
	if items, err := expandMedia(t.Context(), "mcp__astra-media__listen", "listen(/tmp/file.mp3)"); items != nil || err != nil {
		t.Fatal("unrelated text should be ignored")
	}
}

func TestLargeRecordingFitsInline(t *testing.T) {
	path := mediaFixture(t, "recording.wav", "-f", "lavfi", "-i", "anullsrc=d=35:r=192000:cl=stereo", "-c:a", "pcm_s32le")
	const limit = 50 << 20
	if info, err := os.Stat(path); err != nil || info.Size() <= limit {
		t.Fatal("recording must exceed the inline limit")
	}
	items := mediaItems(t, "listen", path)
	if len(items) != 1 || items[0]["type"] != "audio" {
		t.Fatal("expected audio")
	}
	url := items[0]["url"].(string)
	if len(url) > limit {
		t.Fatal("recording exceeds the inline limit")
	}
	audio, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(url, "data:audio/mpeg;base64,"))
	if err != nil {
		t.Fatal(err)
	}
	decode := exec.Command("ffmpeg", "-v", "error", "-i", "pipe:0", "-ar", "8000", "-ac", "1", "-f", "s16le", "pipe:1")
	decode.Stdin = bytes.NewReader(audio)
	samples, err := decode.Output()
	if err != nil || len(samples) < 35*8000*2 {
		t.Fatalf("incomplete audio: %v, %d samples", err, len(samples)/2)
	}
}

func TestMediaRejectsUnknownReference(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	_, err := expandMedia(t.Context(), "mcp__astra-media__listen", "astra-media:00000000000000000000000000000000")
	if err == nil {
		t.Fatal("accepted unknown reference")
	}
}

func TestMediaRejectsInvalidContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "invalid.mp4")
	if err := os.WriteFile(path, []byte("not a video"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, failed := mediaRequest(t, "watch", path); !failed {
		t.Fatal("accepted invalid content")
	}
}

func TestMediaRejectsAudioOnlyWatch(t *testing.T) {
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
