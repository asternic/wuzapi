package main

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func assertFFmpegWhitelistArgs(t *testing.T, name string, args []string, wantFormat string, requireNoStdin bool) {
	t.Helper()
	if requireNoStdin && !slices.Contains(args, "-nostdin") {
		t.Fatalf("%s: missing -nostdin in %v", name, args)
	}
	protoIdx := slices.Index(args, "-protocol_whitelist")
	if protoIdx < 0 || protoIdx+1 >= len(args) || args[protoIdx+1] != "file" {
		t.Fatalf("%s: missing -protocol_whitelist file in %v", name, args)
	}
	fmtIdx := slices.Index(args, "-format_whitelist")
	if fmtIdx < 0 || fmtIdx+1 >= len(args) || args[fmtIdx+1] != wantFormat {
		t.Fatalf("%s: missing -format_whitelist %q in %v", name, wantFormat, args)
	}
	for _, banned := range []string{"hls", "concat", "subfile", "http", "https", "dash", "rtsp"} {
		for _, allowed := range strings.Split(args[fmtIdx+1], ",") {
			if allowed == banned {
				t.Fatalf("%s: dangerous demuxer %q found in format_whitelist %q", name, banned, args[fmtIdx+1])
			}
		}
	}
	if inputIdx := slices.Index(args, "-i"); inputIdx >= 0 {
		if protoIdx > inputIdx || fmtIdx > inputIdx {
			t.Fatalf("%s: whitelist flags must precede -i: %v", name, args)
		}
	}
}

func TestStickerAndTranscodeFFmpegArgsEnforceWhitelists(t *testing.T) {
	assertFFmpegWhitelistArgs(t, "sticker still", stickerFFmpegArgs("/in.png", "/out.webp", false), stillStickerDemuxers, true)
	assertFFmpegWhitelistArgs(t, "sticker video", stickerFFmpegArgs("/in.mp4", "/out.webp", true), videoStickerDemuxers, true)
	assertFFmpegWhitelistArgs(t, "ffprobe", ffprobeArgs("/in.mp4"), transcodeDemuxers, false)
	assertFFmpegWhitelistArgs(t, "waveform", waveformFFmpegArgs("/in.ogg"), transcodeDemuxers, true)
	assertFFmpegWhitelistArgs(t, "thumbnail", videoThumbnailFFmpegArgs("/in.mp4"), transcodeDemuxers, true)
}

func TestRoundSecondsClampsOverflow(t *testing.T) {
	if got := roundSeconds(5e9); got != math.MaxUint32 {
		t.Fatalf("roundSeconds(5e9) = %d, want %d", got, uint32(math.MaxUint32))
	}
	if got := roundSeconds(math.MaxFloat64); got != math.MaxUint32 {
		t.Fatalf("roundSeconds(MaxFloat64) = %d, want %d", got, uint32(math.MaxUint32))
	}
	if got := roundSeconds(-5); got != 0 {
		t.Fatalf("roundSeconds(-5) = %d, want 0", got)
	}
	if got := roundSeconds(0.4); got != 1 {
		t.Fatalf("roundSeconds(0.4) = %d, want 1", got)
	}
	if got := nonNegativeUint32(-10); got != 0 {
		t.Fatalf("nonNegativeUint32(-10) = %d, want 0", got)
	}
	if got := nonNegativeUint32(1280); got != 1280 {
		t.Fatalf("nonNegativeUint32(1280) = %d, want 1280", got)
	}
}

func TestProcessStickerFileRejectsHLSPlaylistSSRF(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg unavailable")
	}

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	store, err := getMediaStore()
	if err != nil {
		t.Fatalf("getMediaStore: %v", err)
	}
	playlist := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\n#EXTINF:10.0,\n" + srv.URL + "/secret.ts\n#EXT-X-ENDLIST\n"
	input, out, err := store.create("evil.mp4", "video/mp4")
	if err != nil {
		t.Fatalf("store.create: %v", err)
	}
	if _, err := out.WriteString(playlist); err != nil {
		out.Close()
		input.Close()
		t.Fatalf("write playlist: %v", err)
	}
	out.Close()
	defer input.Close()
	if err := input.refresh(); err != nil {
		t.Fatalf("input.refresh: %v", err)
	}

	res, err := processStickerFile(context.Background(), input, "video/mp4", "", "", "", nil)
	if res != nil && res != input {
		res.Close()
	}
	if err == nil {
		t.Fatal("expected HLS playlist sticker conversion to fail, got nil")
	}
	if hits.Load() != 0 {
		t.Fatalf("FFmpeg fetched internal HTTP server %d times (SSRF!)", hits.Load())
	}
	if strings.Contains(err.Error(), input.Path) || strings.Contains(err.Error(), "Invalid data found") {
		t.Fatalf("sticker error leaked raw FFmpeg diagnostics/path: %v", err)
	}
}

func TestProcessStickerFileCancelledContextDoesNotLeakPermit(t *testing.T) {
	store, err := getMediaStore()
	if err != nil {
		t.Fatalf("getMediaStore: %v", err)
	}
	input, out, err := store.create("c.png", "image/png")
	if err != nil {
		t.Fatalf("store.create: %v", err)
	}
	out.Close()
	defer input.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := processStickerFile(ctx, input, "image/png", "", "", "", nil); err == nil {
		t.Fatal("expected error for cancelled context")
	}
	// Verify media semaphore permit was not leaked.
	release, err := store.acquire(context.Background())
	if err != nil {
		t.Fatalf("store.acquire failed after cancelled sticker processing: %v", err)
	}
	release()
}
