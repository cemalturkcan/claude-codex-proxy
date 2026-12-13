package main

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

const audioOmitted = "[Audio omitted to fit the combined audio limit.]"

func markFrom(t *testing.T, tool, path string, start int) string {
	t.Helper()
	requireMediaEnv(t)
	marker, err := markMedia(t.Context(), tool, path, start)
	if err != nil {
		t.Fatal(err)
	}
	return marker
}

func listenRequest(t *testing.T, markers ...string) Request {
	t.Helper()
	req := Request{Model: "gpt-6.3-astra"}
	for i, marker := range markers {
		id := "call" + string(rune('a'+i))
		call, _ := json.Marshal([]Object{{"type": "tool_use", "name": "mcp__astra-media__listen", "id": id, "input": Object{}}})
		result, _ := json.Marshal([]Object{{"type": "tool_result", "tool_use_id": id, "content": marker}})
		req.Messages = append(req.Messages, Message{"assistant", call}, Message{"user", result})
	}
	return req
}

type sentPart struct {
	Type, Text, ImageURL, AudioURL string
}

func sentParts(t *testing.T, input string) []sentPart {
	t.Helper()
	var items []struct {
		Type, Role string
		Content    []struct {
			Type     string
			Text     string
			ImageURL string `json:"image_url"`
			AudioURL string `json:"audio_url"`
		}
	}
	if err := json.Unmarshal([]byte(input), &items); err != nil {
		t.Fatal(err)
	}
	var parts []sentPart
	for _, item := range items {
		if item.Type == "message" && item.Role == "user" {
			for _, c := range item.Content {
				parts = append(parts, sentPart{c.Type, c.Text, c.ImageURL, c.AudioURL})
			}
		}
	}
	return parts
}

func sentAudio(t *testing.T, input string) []Object {
	t.Helper()
	var audio []Object
	for _, p := range sentParts(t, input) {
		if p.Type == "input_audio" {
			audio = append(audio, Object{"url": p.AudioURL})
		}
	}
	return audio
}

func sentTexts(t *testing.T, input string, text string) int {
	t.Helper()
	n := 0
	for _, p := range sentParts(t, input) {
		if p.Type == "input_text" && p.Text == text {
			n++
		}
	}
	return n
}

func sentSeconds(t *testing.T, input string) float64 {
	t.Helper()
	total := 0.0
	for _, audio := range sentAudio(t, input) {
		total += audioSeconds(t, audio)
	}
	return total
}

func TestBudgetSendsBothSegmentsOfA1370SecondRecording(t *testing.T) {
	mediaEnv(t)
	input := mediaInput(t, listenRequest(t, mark(t, "listen", toneFixture(t, 1370))))
	if got := len(sentAudio(t, input)); got != 2 {
		t.Fatalf("%d audio parts", got)
	}
}

func TestBudgetSendsOnlyTheFirstSegmentOfA1500SecondRecording(t *testing.T) {
	mediaEnv(t)
	input := mediaInput(t, listenRequest(t, mark(t, "listen", toneFixture(t, 1500))))
	if got := sentSeconds(t, input); math.Abs(got-mediaSegment) > 1 {
		t.Fatalf("%v s sent", got)
	}
}

func TestBudgetCoverageIsInTheToolOutput(t *testing.T) {
	mediaEnv(t)
	input := mediaInput(t, listenRequest(t, mark(t, "listen", toneFixture(t, 1500))))
	if output := toolOutputText(t, input); output != "Media attached below. Audio covers 00:00-19:50 of 25:00; call again with start=1190 for a later part." {
		t.Fatal(output)
	}
}

func TestBudgetCoverageStopsAtTheEndOfTheSound(t *testing.T) {
	mediaEnv(t)
	path := mediaFixture(t, "clip.mp4", "-f", "lavfi", "-i", "testsrc2=size=32x24:rate=1:duration=1560", "-f", "lavfi", "-i", "sine=sample_rate=8000:duration=1500", "-c:v", "mpeg4")
	input := mediaInput(t, listenRequest(t, mark(t, "listen", path)))
	if output := toolOutputText(t, input); output != "Media attached below. Audio covers 00:00-19:50 of 25:00; call again with start=1190 for a later part." {
		t.Fatal(output)
	}
}

func TestBudgetNotesThePartiallyOmittedRecordingOnce(t *testing.T) {
	mediaEnv(t)
	input := mediaInput(t, listenRequest(t, mark(t, "listen", toneFixture(t, 1500))))
	if got := sentTexts(t, input, audioOmitted); got != 1 {
		t.Fatalf("%d notes", got)
	}
}

func TestBudgetKeepsTheNewerRecordingWhole(t *testing.T) {
	mediaEnv(t)
	older, newer := mark(t, "listen", toneFixture(t, 700)), mark(t, "listen", toneFixture(t, 800))
	if got := sentSeconds(t, mediaInput(t, listenRequest(t, older, newer))); math.Abs(got-800) > 1 {
		t.Fatalf("%v s sent", got)
	}
}

func TestBudgetReplacesTheOlderRecordingWithTheNote(t *testing.T) {
	mediaEnv(t)
	older, newer := mark(t, "listen", toneFixture(t, 700)), mark(t, "listen", toneFixture(t, 800))
	if got := sentTexts(t, mediaInput(t, listenRequest(t, older, newer)), audioOmitted); got != 1 {
		t.Fatalf("%d notes", got)
	}
}

func TestBudgetTranslatesTheSameRequestToTheSameBytes(t *testing.T) {
	mediaEnv(t)
	req := listenRequest(t, mark(t, "listen", toneFixture(t, 700)), mark(t, "listen", toneFixture(t, 800)))
	if first, second := mediaInput(t, req), mediaInput(t, req); first != second {
		t.Fatal("translations differ")
	}
}

func TestBudgetKeepsFramesWhenAudioIsOmitted(t *testing.T) {
	mediaEnv(t)
	clip := mark(t, "watch", mediaFixture(t, "clip.mp4", "-f", "lavfi", "-i", "testsrc2=size=32x24:rate=10:duration=1", "-f", "lavfi", "-i", "sine=sample_rate=8000:duration=100", "-c:v", "mpeg4"))
	req := listenRequest(t, clip, mark(t, "listen", toneFixture(t, 1300)))
	req.Messages[0].Content = json.RawMessage(strings.Replace(string(req.Messages[0].Content), "listen", "watch", 1))
	images := 0
	for _, p := range sentParts(t, mediaInput(t, req)) {
		if p.Type == "input_image" {
			images++
		}
	}
	if images == 0 {
		t.Fatal("frames dropped")
	}
}

func TestBudgetOmitsTheOlderVideoSound(t *testing.T) {
	mediaEnv(t)
	clip := mark(t, "watch", mediaFixture(t, "clip.mp4", "-f", "lavfi", "-i", "testsrc2=size=32x24:rate=10:duration=1", "-f", "lavfi", "-i", "sine=sample_rate=8000:duration=100", "-c:v", "mpeg4"))
	req := listenRequest(t, clip, mark(t, "listen", toneFixture(t, 1300)))
	req.Messages[0].Content = json.RawMessage(strings.Replace(string(req.Messages[0].Content), "listen", "watch", 1))
	if got := sentTexts(t, mediaInput(t, req), audioOmitted); got != 1 {
		t.Fatalf("%d notes", got)
	}
}

func TestStartSendsTheRemainingAudio(t *testing.T) {
	mediaEnv(t)
	input := mediaInput(t, listenRequest(t, markFrom(t, "listen", toneFixture(t, 1500), 1190)))
	if got := sentSeconds(t, input); math.Abs(got-310) > 1 {
		t.Fatalf("%v s sent", got)
	}
}

func TestStartLabelsTheAbsoluteOffset(t *testing.T) {
	mediaEnv(t)
	input := mediaInput(t, listenRequest(t, markFrom(t, "listen", toneFixture(t, 1500), 1190)))
	if got := sentTexts(t, input, "Audio part 1/1, starts at 19:50"); got != 1 {
		t.Fatal(sentParts(t, input)[0].Text)
	}
}

func TestStartIsPartOfTheExpansionKey(t *testing.T) {
	mediaEnv(t)
	path := toneFixture(t, 1500)
	expanded(t, mark(t, "listen", path))
	total := 0.0
	for _, audio := range itemsOf(expanded(t, markFrom(t, "listen", path, 1190)), "audio") {
		total += audioSeconds(t, audio)
	}
	if math.Abs(total-310) > 1 {
		t.Fatalf("%v s", total)
	}
}

func TestStartIsStoredInTheRecord(t *testing.T) {
	mediaEnv(t)
	record, err := loadMediaRecord(markFrom(t, "listen", toneFixture(t, 3), 2))
	if err != nil || record.Start != 2 {
		t.Fatal(err, record)
	}
}

func TestStartAtTheEndIsAToolError(t *testing.T) {
	mediaEnv(t)
	if text, failed := mediaCall(t, "listen", Object{"path": toneFixture(t, 3), "start": 3}); !failed {
		t.Fatal(text)
	}
}

func TestNegativeStartIsAToolError(t *testing.T) {
	mediaEnv(t)
	if text, failed := mediaCall(t, "listen", Object{"path": toneFixture(t, 3), "start": -1}); !failed {
		t.Fatal(text)
	}
}

func TestStartFromTheToolCallIsStored(t *testing.T) {
	mediaEnv(t)
	text, failed := mediaCall(t, "listen", Object{"path": toneFixture(t, 3), "start": 2})
	marker, _, _ := strings.Cut(text, "\n")
	record, err := loadMediaRecord(marker)
	if failed || err != nil || record.Start != 2 {
		t.Fatal(marker, err)
	}
}

func TestToolSchemaOffersStart(t *testing.T) {
	result, _ := mediaRPC("tools/list", mediaRequestParams{})
	for _, tool := range result["tools"].([]Object) {
		properties := tool["inputSchema"].(Object)["properties"].(Object)
		if start, ok := properties["start"].(Object); !ok || start["type"] != "integer" {
			t.Fatal(tool["name"], properties)
		}
	}
}

func TestEstimateCountsOnlySentAudio(t *testing.T) {
	mediaEnv(t)
	if got := estimateTokens(listenRequest(t, mark(t, "listen", toneFixture(t, 1500))), 0); got != mediaSegment*10 {
		t.Fatal(got)
	}
}

func TestAllotmentKeepsASmallOlderRecordingAfterAnOversizedOne(t *testing.T) {
	if kept := allotAudio([][]float64{{200}, {700}, {800}}); kept[0] != 1 {
		t.Fatalf("kept %v", kept)
	}
}

func TestEstimateCountsTheRecordingTheTranslatorSends(t *testing.T) {
	mediaEnv(t)
	q := listenRequest(t, mark(t, "listen", toneFixture(t, 700)), mark(t, "listen", toneFixture(t, 800)))
	var calls, results []json.RawMessage
	for _, i := range []int{0, 2} {
		var one []json.RawMessage
		json.Unmarshal(q.Messages[i].Content, &one)
		calls = append(calls, one...)
	}
	for _, i := range []int{3, 1} {
		var one []json.RawMessage
		json.Unmarshal(q.Messages[i].Content, &one)
		results = append(results, one...)
	}
	q.Messages = []Message{{"assistant", encodeJSON(calls)}, {"user", encodeJSON(results)}}
	sent := sentSeconds(t, mediaInput(t, q))
	if got, want := estimateTokens(q, 0), int(math.Ceil(sent*10)); math.Abs(float64(got-want)) > 10 {
		t.Fatalf("sent %.1f s, estimated %d audio tokens", sent, got)
	}
}

func rpcErrorCode(t *testing.T, arguments string) float64 {
	t.Helper()
	res := handleMediaRPC([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"listen","arguments":` + arguments + `}}`))
	failure, ok := res["error"].(Object)
	if !ok {
		t.Fatalf("no JSON-RPC error: %v", res)
	}
	return float64(failure["code"].(int))
}

func TestNullStartIsInvalidParams(t *testing.T) {
	mediaEnv(t)
	if code := rpcErrorCode(t, `{"path":"`+toneFixture(t, 1)+`","start":null}`); code != -32602 {
		t.Fatal(code)
	}
}

func TestFractionalStartIsInvalidParams(t *testing.T) {
	mediaEnv(t)
	if code := rpcErrorCode(t, `{"path":"`+toneFixture(t, 3)+`","start":1.5}`); code != -32602 {
		t.Fatal(code)
	}
}

func shortSoundVideo(t *testing.T) string {
	t.Helper()
	return mediaFixture(t, "short.mp4", "-f", "lavfi", "-i", "testsrc2=size=32x24:rate=10:duration=4", "-f", "lavfi", "-i", "sine=sample_rate=8000:duration=1", "-c:v", "mpeg4")
}

func TestWatchFromPastTheSoundKeepsTheFrames(t *testing.T) {
	mediaEnv(t)
	items := expanded(t, markFrom(t, "watch", shortSoundVideo(t), 2))
	if len(itemsOf(items, "image")) == 0 {
		t.Fatal("no frames")
	}
}

func TestWatchFromPastTheSoundSendsNoAudio(t *testing.T) {
	mediaEnv(t)
	input := mediaInput(t, toolRequest(t, "mcp__astra-media__watch", "", markFrom(t, "watch", shortSoundVideo(t), 2)))
	if n := len(sentAudio(t, input)); n != 0 {
		t.Fatalf("%d audio parts", n)
	}
}

func TestWatchFromPastTheSoundSaysThereIsNoSound(t *testing.T) {
	mediaEnv(t)
	input := mediaInput(t, toolRequest(t, "mcp__astra-media__watch", "", markFrom(t, "watch", shortSoundVideo(t), 2)))
	if output := toolOutputText(t, input); output != "Media attached below. No sound after 00:01." {
		t.Fatal(output)
	}
}

func TestListenFromPastTheSoundIsAToolError(t *testing.T) {
	mediaEnv(t)
	if text, failed := mediaCall(t, "listen", Object{"path": shortSoundVideo(t), "start": 2}); !failed {
		t.Fatal(text)
	}
}

func TestEstimateCountsNoAudioPastTheSound(t *testing.T) {
	mediaEnv(t)
	marker := markFrom(t, "watch", shortSoundVideo(t), 2)
	record, err := loadMediaRecord(marker)
	if err != nil {
		t.Fatal(err)
	}
	if got := estimateTokens(toolRequest(t, "mcp__astra-media__watch", "", marker), 0); got != mediaTokens(record, nil) {
		t.Fatalf("estimated %d, frames alone %d", got, mediaTokens(record, nil))
	}
}

func TestAllotmentKeepsOnlyTheLeadingSegmentsThatFit(t *testing.T) {
	if got := allotAudio([][]float64{{1300, 100, 50}}); len(got) != 1 || got[0] != 1 {
		t.Fatal(got)
	}
}

func TestRecordingLongerThan1380SecondsDoesNotFit(t *testing.T) {
	if got := allotAudio([][]float64{{1390}}); len(got) != 1 || got[0] != 0 {
		t.Fatal(got)
	}
}

func TestOmittedPartLosesItsLabel(t *testing.T) {
	items := []Object{{"type": "text", "text": "Audio part 1/2"}, {"type": "audio", "start": 0.0}, {"type": "text", "text": "Audio part 2/2"}, {"type": "audio", "start": 600.0}}
	out, _ := omitAudio(items, 1)
	if labels := itemLabels(out); strings.Join(labels, "|") != "Audio part 1/2|"+audioOmitted {
		t.Fatal(labels)
	}
}
