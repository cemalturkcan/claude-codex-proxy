package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

type mediaRunCounter struct {
	ffmpeg, all atomic.Int32
	started     chan struct{}
}

func countMediaRuns(t *testing.T, gate chan struct{}) *mediaRunCounter {
	t.Helper()
	counter := &mediaRunCounter{started: make(chan struct{}, 64)}
	original := mediaExec
	mediaExec = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		defer func() { counter.started <- struct{}{} }()
		counter.all.Add(1)
		if name == "ffmpeg" {
			counter.ffmpeg.Add(1)
			if gate != nil {
				<-gate
			}
		}
		return original(ctx, name, args...)
	}
	t.Cleanup(func() { mediaExec = original })
	return counter
}

func cacheEntries(t *testing.T, cache string) []os.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(cache, "claude-codex-proxy", "expansions"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return entries
}

func waitFor(t *testing.T, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func flightWaiters(key string) int {
	mediaFlights.Lock()
	defer mediaFlights.Unlock()
	if f := mediaFlights.runs[key]; f != nil {
		return f.waiters
	}
	return 0
}

type sharedRun struct {
	counter   *mediaRunCounter
	cancelled error
	items     []Object
	err       error
}

func runSharedExpansion(t *testing.T) sharedRun {
	t.Helper()
	mediaEnv(t)
	path := toneFixture(t, 1)
	data, _ := os.ReadFile(path)
	marker := mark(t, "listen", path)
	gate := make(chan struct{})
	counter := countMediaRuns(t, gate)
	first, cancel := context.WithCancel(t.Context())
	firstDone := make(chan error)
	go func() {
		_, err := expandMedia(first, marker)
		firstDone <- err
	}()
	key := (&mediaRecord{SHA256: fileHash(data), Tool: "listen"}).key()
	waitFor(t, func() bool { return flightWaiters(key) == 1 })
	type result struct {
		items []Object
		err   error
	}
	secondDone := make(chan result)
	go func() {
		items, err := expandMedia(t.Context(), marker)
		secondDone <- result{items, err}
	}()
	waitFor(t, func() bool { return flightWaiters(key) == 2 })
	cancel()
	cancelled := <-firstDone
	close(gate)
	second := <-secondDone
	return sharedRun{counter: counter, cancelled: cancelled, items: second.items, err: second.err}
}

func TestConcurrentExpansionsShareOneRun(t *testing.T) {
	if run := runSharedExpansion(t); run.counter.ffmpeg.Load() != 1 {
		t.Fatalf("%d ffmpeg runs", run.counter.ffmpeg.Load())
	}
}

func TestCancelledWaiterReturnsItsCancellation(t *testing.T) {
	if run := runSharedExpansion(t); run.cancelled != context.Canceled {
		t.Fatal(run.cancelled)
	}
}

func TestCancelledWaiterLeavesSharedRunToOthers(t *testing.T) {
	if run := runSharedExpansion(t); run.err != nil || len(itemsOf(run.items, "audio")) != 1 {
		t.Fatal(run.err, run.items)
	}
}

func TestAbandonedExpansionIsCancelledAndRemoved(t *testing.T) {
	_, cache, _ := mediaEnv(t)
	marker := mark(t, "listen", toneFixture(t, 1))
	gate := make(chan struct{})
	counter := countMediaRuns(t, gate)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() {
		_, err := expandMedia(ctx, marker)
		done <- err
	}()
	waitFor(t, func() bool { return len(cacheEntries(t, cache)) == 1 })
	cancel()
	<-done
	close(gate)
	<-counter.started
	waitFor(t, func() bool { return len(cacheEntries(t, cache)) == 0 })
}

func TestExpansionCacheHitRunsNoFFmpeg(t *testing.T) {
	mediaEnv(t)
	marker := mark(t, "listen", toneFixture(t, 1))
	expanded(t, marker)
	counter := countMediaRuns(t, nil)
	expanded(t, marker)
	if counter.all.Load() != 0 {
		t.Fatalf("%d runs", counter.all.Load())
	}
}

func TestExpansionCacheServesSameItems(t *testing.T) {
	mediaEnv(t)
	marker := mark(t, "listen", toneFixture(t, 1))
	first := string(encodeJSON(expanded(t, marker)))
	if second := string(encodeJSON(expanded(t, marker))); second != first {
		t.Fatal("cached items differ")
	}
}

func TestChangedSourceIsUnavailable(t *testing.T) {
	mediaEnv(t)
	path := toneFixture(t, 1)
	marker := mark(t, "listen", path)
	if err := os.WriteFile(path, []byte("replaced"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := expandMedia(t.Context(), marker); err != errMediaUnavailable {
		t.Fatal(err)
	}
}

func TestChangedSourceOfSameSizeIsUnavailable(t *testing.T) {
	mediaEnv(t)
	path := toneFixture(t, 1)
	marker := mark(t, "listen", path)
	data, _ := os.ReadFile(path)
	data[len(data)-1] ^= 0xff
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := expandMedia(t.Context(), marker); err != errMediaUnavailable {
		t.Fatal(err)
	}
}

func TestDeletedSourceWithCacheEntryIsServed(t *testing.T) {
	mediaEnv(t)
	path := toneFixture(t, 1)
	marker := mark(t, "listen", path)
	expanded(t, marker)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if items := expanded(t, marker); len(itemsOf(items, "audio")) != 1 {
		t.Fatal(items)
	}
}

func TestCachedAudioUsesTheSoundDurationWithoutTheSource(t *testing.T) {
	mediaEnv(t)
	path := shortSoundVideo(t)
	marker := mark(t, "watch", path)
	record, err := loadMediaRecord(marker)
	if err != nil {
		t.Fatal(err)
	}
	cache, err := mediaCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	items := expanded(t, marker)
	itemsOf(items, "audio")[0]["duration"] = record.Duration
	if err := os.WriteFile(filepath.Join(cache, record.key(), "items.json"), encodeJSON(items), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".offline"); err != nil {
		t.Fatal(err)
	}
	if duration := itemsOf(expanded(t, marker), "audio")[0]["duration"]; duration != 1.0 {
		t.Fatalf("cached audio duration: %v", duration)
	}
}

func TestDeletedSourceWithoutCacheEntryIsUnavailable(t *testing.T) {
	mediaEnv(t)
	path := toneFixture(t, 1)
	marker := mark(t, "listen", path)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := expandMedia(t.Context(), marker); err != errMediaUnavailable {
		t.Fatal(err)
	}
}

func agedEntry(t *testing.T, cache, name string, age time.Duration) string {
	t.Helper()
	dir := filepath.Join(cache, "claude-codex-proxy", "expansions", name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-age)
	if err := os.Chtimes(dir, when, when); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCleanupRemovesEntriesOlderThanSevenDays(t *testing.T) {
	_, cache, _ := mediaEnv(t)
	dir := agedEntry(t, cache, "old-listen-"+mediaVersion, 8*24*time.Hour)
	cleanMediaCache(time.Now())
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestCleanupKeepsRecentEntries(t *testing.T) {
	_, cache, _ := mediaEnv(t)
	dir := agedEntry(t, cache, "recent-listen-"+mediaVersion, 6*24*time.Hour)
	cleanMediaCache(time.Now())
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
}

func TestCacheUseTouchesEntry(t *testing.T) {
	_, cache, _ := mediaEnv(t)
	path := toneFixture(t, 1)
	data, _ := os.ReadFile(path)
	marker := mark(t, "listen", path)
	expanded(t, marker)
	dir := agedEntry(t, cache, (&mediaRecord{SHA256: fileHash(data), Tool: "listen"}).key(), 6*24*time.Hour)
	expanded(t, marker)
	if info, err := os.Stat(dir); err != nil || time.Since(info.ModTime()) > time.Minute {
		t.Fatal(err)
	}
}

func TestRewriteDuringConversionKeepsTheVerifiedRecording(t *testing.T) {
	_, cache, _ := mediaEnv(t)
	path := toneFixture(t, 1)
	other := mediaFixture(t, "other.wav", "-f", "lavfi", "-i", "sine=frequency=880:sample_rate=8000:duration=1", "-c:a", "pcm_u8")
	original, _ := os.ReadFile(path)
	replacement, _ := os.ReadFile(other)
	if len(original) != len(replacement) {
		t.Fatal("fixtures differ in size")
	}
	marker := mark(t, "listen", path)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	want := string(encodeJSON(expanded(t, marker)))
	t.Setenv("XDG_CACHE_HOME", cache)
	gate := make(chan struct{})
	counter := countMediaRuns(t, gate)
	done := make(chan error, 1)
	go func() {
		_, err := expandMedia(t.Context(), marker)
		done <- err
	}()
	waitFor(t, func() bool { return counter.ffmpeg.Load() > 0 })
	err := os.WriteFile(path, replacement, 0600)
	close(gate)
	if err != nil || <-done != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	if got := string(encodeJSON(expanded(t, marker))); got != want {
		t.Fatal("the cache holds other content under the recorded digest")
	}
}

func TestExpansionLeavesNoSourceCopyDuringConversion(t *testing.T) {
	mediaEnv(t)
	marker := mark(t, "listen", toneFixture(t, 1))
	cache, err := mediaCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	original := mediaExec
	t.Cleanup(func() { mediaExec = original })
	mediaExec = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		if name == "ffmpeg" {
			copies, err := filepath.Glob(filepath.Join(cache, "*", "source"))
			if err != nil || len(copies) != 0 {
				t.Errorf("named source copies during conversion: %v, %v", copies, err)
			}
		}
		return original(ctx, name, args...)
	}
	expanded(t, marker)
}

func TestExpansionEntryHoldsNoSourceCopy(t *testing.T) {
	_, cache, _ := mediaEnv(t)
	path := toneFixture(t, 1)
	data, _ := os.ReadFile(path)
	expanded(t, mark(t, "listen", path))
	entries, err := os.ReadDir(filepath.Join(cache, "claude-codex-proxy", "expansions", (&mediaRecord{SHA256: fileHash(data), Tool: "listen"}).key()))
	if err != nil || len(entries) != 1 || entries[0].Name() != "items.json" {
		t.Fatal(err, entries)
	}
}

func TestChangedSourceLeavesNothingInTheCache(t *testing.T) {
	_, cache, _ := mediaEnv(t)
	path := toneFixture(t, 1)
	marker := mark(t, "listen", path)
	data, _ := os.ReadFile(path)
	data[len(data)-1] ^= 0xff
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	expandMedia(t.Context(), marker)
	if entries := cacheEntries(t, cache); len(entries) != 0 {
		t.Fatal(entries)
	}
}

func TestExpansionLeavesOldEntriesToTheGateway(t *testing.T) {
	_, cache, _ := mediaEnv(t)
	dir := agedEntry(t, cache, "old-listen-"+mediaVersion, 8*24*time.Hour)
	expanded(t, mark(t, "listen", toneFixture(t, 1)))
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
}
