package audio

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"rpg-transcriber/internal/config"
	"rpg-transcriber/internal/model"
)

func hybridFixture() []byte {
	// Isolated short replies around one long utterance, plus quiet speech.
	pcm := make([]byte, 32000)
	pcm = append(pcm, voicedPCM(4800)...)
	pcm = append(pcm, make([]byte, 32000)...)
	pcm = append(pcm, voicedPCM(48000)...)
	pcm = append(pcm, make([]byte, 32000)...)
	pcm = append(pcm, voicedPCM(6400)...)
	pcm = append(pcm, make([]byte, 32000)...)
	quiet := voicedPCM(6400)
	for i := 0; i < len(quiet); i += 2 {
		binary.LittleEndian.PutUint16(quiet[i:], uint16(int16(binary.LittleEndian.Uint16(quiet[i:]))/100))
	}
	pcm = append(pcm, quiet...)
	return append(pcm, make([]byte, 32000)...)
}

func TestHybridFixture(t *testing.T) {
	pcm := hybridFixture()
	cfg := config.Config{VADProvider: "silero", WebRTCMode: 2, SileroVADThreshold: .5, VADMinSpeechMS: 500, VADMinSilenceMS: 500, VADSpeechPadMS: 200}
	primary, err := DetectPCM(context.Background(), cfg, bytes.NewReader(pcm))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := DetectPCM(context.Background(), config.Config{VADProvider: "webrtc", WebRTCMode: 2, VADMinSpeechMS: 100, VADMinSilenceMS: 500, VADSpeechPadMS: 200}, bytes.NewReader(pcm))
	if err != nil {
		t.Fatal(err)
	}
	ms := time.Millisecond
	wantRaw := []timeRange{{800 * ms, 1620 * ms}, {2100 * ms, 5620 * ms}, {6100 * ms, 7020 * ms}, {7500 * ms, 8400 * ms}}
	if !reflect.DeepEqual(raw, wantRaw) {
		t.Fatalf("expected WebRTC to detect even the long and quiet candidates: %v", raw)
	}
	var candidates []timeRange
	if err := scanRescues(context.Background(), bytes.NewReader(pcm), int64(len(pcm)), 2, [][]timeRange{nil}, func(_ int, r timeRange) error {
		candidates = append(candidates, r)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wantPrimary := []timeRange{{4088 * ms, 5576 * ms}}
	wantReplies := []timeRange{{800 * ms, 1620 * ms}, {6100 * ms, 7020 * ms}}
	if !reflect.DeepEqual(primary, wantPrimary) || !reflect.DeepEqual(candidates, []timeRange{wantReplies[0], wantRaw[1], wantReplies[1]}) {
		t.Fatalf("primary=%v candidates=%v", primary, candidates)
	}
	// The first reply overlaps only padding of one primary setting; the
	// second touches an interval boundary and must still be rescued.
	other := []timeRange{{0, 810 * ms}, {7020 * ms, 8 * time.Second}}
	got, err := RescuePCMVariants(context.Background(), bytes.NewReader(pcm), int64(len(pcm)), 2, [][]timeRange{primary, other})
	// The other setting leaves the full, sufficiently modulated long span free.
	want := [][]timeRange{append(wantPrimary, wantReplies...), append(other, wantRaw[1], wantReplies[1])}
	if err != nil || !reflect.DeepEqual(got, want) || !reflect.DeepEqual(primary, wantPrimary) {
		t.Fatalf("variants=%v want=%v err=%v", got, want, err)
	}
	shortCfg := cfg
	shortCfg.VADMinSpeechMS = 64
	shortCfg.SileroVADThreshold = .3
	shortPrimary, err := DetectPCM(context.Background(), shortCfg, bytes.NewReader(pcm))
	if err != nil {
		t.Fatal(err)
	}
	if len(shortPrimary) != 3 {
		t.Fatalf("expected all three utterances at lower threshold: %v", shortPrimary)
	}
	shortCfg.VADProvider = "hybrid"
	covered, err := DetectPCM(context.Background(), shortCfg, bytes.NewReader(pcm))
	if err != nil || !reflect.DeepEqual(covered, shortPrimary) {
		t.Fatalf("duplicate rescue: %v want %v err=%v", covered, shortPrimary, err)
	}
	cfg.VADProvider = "hybrid"
	combined, err := DetectPCM(context.Background(), cfg, bytes.NewReader(pcm))
	if err != nil || !reflect.DeepEqual(combined, want[0]) {
		t.Fatalf("hybrid=%v want=%v err=%v", combined, want[0], err)
	}
	for _, cancelReply := range []bool{false, true} {
		streamCfg, track, dir, pidPath := fakeDecoder(t, pcm, true)
		cfg.FFmpegPath = streamCfg.FFmpegPath
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		var emitted []timeRange
		var progress []time.Duration
		err := StreamSpeechChunks(ctx, cfg, track, dir, func(chunk model.AudioChunk) error {
			checkWAV(t, chunk, pcm)
			emitted = append(emitted, timeRange{chunk.Start, chunk.Start + chunk.Duration})
			if chunk.Index != len(emitted) || len(progress) != 0 {
				t.Fatalf("index=%d, progress=%v", chunk.Index, progress)
			}
			if chunk.Index == 1 {
				return os.WriteFile(filepath.Join(filepath.Dir(dir), "release"), nil, 0600)
			}
			if cancelReply {
				cancel()
			}
			return nil
		}, func(pos time.Duration) { progress = append(progress, pos) })
		cancel()
		if cancelReply {
			if !errors.Is(err, context.Canceled) || !reflect.DeepEqual(emitted, want[0][:2]) || len(progress) != 0 {
				t.Fatalf("canceled stream=%v progress=%v err=%v", emitted, progress, err)
			}
		} else if err != nil || !reflect.DeepEqual(emitted, want[0]) || !reflect.DeepEqual(progress, []time.Duration{time.Duration(len(pcm)/2) * sampleDuration}) {
			t.Fatalf("stream=%v progress=%v err=%v", emitted, progress, err)
		}
		checkDecoderReaped(t, dir, pidPath)
	}
	// Exercise the real decoder on the same deterministic audio fixture.
	if ffmpeg, err := exec.LookPath("ffmpeg"); err == nil {
		dir := t.TempDir()
		path := filepath.Join(dir, "fixture.wav")
		if err := writeChunkWAV(bytes.NewReader(pcm), path, timeRange{0, time.Duration(len(pcm)/2) * sampleDuration}); err != nil {
			t.Fatal(err)
		}
		cfg.FFmpegPath = ffmpeg
		chunks, err := SpeechChunks(context.Background(), cfg, model.AudioTrack{Path: path, DiscordHandle: "speaker"}, dir)
		if err != nil || len(chunks) != len(want[0]) {
			t.Fatalf("real decoder: %v %v", chunks, err)
		}
		for i, chunk := range chunks {
			if chunk.Index != i+1 || (timeRange{chunk.Start, chunk.Start + chunk.Duration}) != want[0][i] {
				t.Fatalf("real decoder chunk %v want %v", chunk, want[0][i])
			}
			checkWAV(t, chunk, pcm)
		}
	}
}

func TestRescueSpan(t *testing.T) {
	ms := time.Millisecond
	for _, tc := range []struct {
		name      string
		duration  time.Duration
		primary   []timeRange
		amplitude func(int) int16
		floor     float64
		want      []timeRange
	}{
		{"legacy under 400ms", 300 * ms, nil, func(int) int16 { return 260 }, 260, []timeRange{{0, 300 * ms}}},
		{"quiet under 400ms", 399 * ms, nil, func(int) int16 { return 180 }, 110, nil},
		{"quiet at 400ms", 400 * ms, nil, func(int) int16 { return 180 }, 110, []timeRange{{0, 400 * ms}}},
		{"quiet below floor", 400 * ms, nil, func(int) int16 { return 109 }, 110, nil},
		{"quiet impulse", 400 * ms, nil, func(i int) int16 {
			if i == 5 {
				return 800
			}
			return 0
		}, 110, nil},
		{"legacy impulse at 260", 500 * ms, nil, func(i int) int16 {
			if i == 5 {
				return 1300
			}
			return 0
		}, 110, []timeRange{{0, 500 * ms}}},
		{"quiet three consecutive", 400 * ms, nil, func(i int) int16 {
			if i < 3 {
				return 500
			}
			return 0
		}, 110, nil},
		{"quiet four consecutive", 400 * ms, nil, func(i int) int16 {
			if i < 4 {
				return 500
			}
			return 0
		}, 110, []timeRange{{0, 400 * ms}}},
		{"quiet noncontiguous", 400 * ms, nil, func(i int) int16 {
			if i%5 < 2 {
				return 300
			}
			return 0
		}, 110, nil},
		{"quiet incomplete fourth", 400*ms + sampleDuration, nil, func(i int) int16 {
			if i >= 17 {
				return 500
			}
			return 0
		}, 110, nil},
		{"quiet exact threshold", 400 * ms, nil, func(i int) int16 {
			// Overall RMS is 200; the first four frames are exactly half.
			return [...]int16{100, 100, 100, 100, 0, 600, 0, 600, 0, 200, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}[i]
		}, 200, []timeRange{{0, 400 * ms}}},
		{"quiet just below threshold", 400 * ms, nil, func(i int) int16 {
			return [...]int16{99, 99, 99, 99, 0, 600, 0, 600, 0, 200, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}[i]
		}, 110, nil},
		{"short overlap", 2500 * ms, []timeRange{{2499 * ms, 2500 * ms}}, func(int) int16 { return 600 }, 110, nil},
		{"short maximum", 2500 * ms, nil, func(int) int16 { return 180 }, 110, []timeRange{{0, 2500 * ms}}},
		{"long minimum", 2500*ms + sampleDuration, nil, modulatedAmplitude, 260, []timeRange{{0, 2500*ms + sampleDuration}}},
		{"long maximum", 10 * time.Second, nil, modulatedAmplitude, 260, []timeRange{{0, 10 * time.Second}}},
		{"too long", 10*time.Second + sampleDuration, nil, modulatedAmplitude, 260, nil},
		{"constant noise", 3 * time.Second, nil, func(int) int16 { return 1000 }, 260, nil},
		{"click", 3 * time.Second, nil, func(i int) int16 {
			if i == 0 {
				return 32767
			}
			return 0
		}, 260, nil},
		{"loud brief bursts", 3 * time.Second, nil, func(i int) int16 {
			if i%10 < 2 {
				return 5000
			}
			return 50
		}, 260, nil},
		{"seven consecutive", 3 * time.Second, nil, func(i int) int16 {
			if i%25 < 7 {
				return 2000
			}
			return 100
		}, 260, nil},
		{"eight consecutive", 3 * time.Second, nil, func(i int) int16 {
			if i%25 < 8 {
				return 2000
			}
			return 100
		}, 260, []timeRange{{0, 3 * time.Second}}},
		{"quiet modulation", 3 * time.Second, nil, func(i int) int16 { return modulatedAmplitude(i) / 10 }, 110, nil},
		{"subtract all", 16 * time.Second, []timeRange{{0, time.Second}, {4 * time.Second, 5 * time.Second}, {8 * time.Second, 9 * time.Second}, {12 * time.Second, 15 * time.Second}}, modulatedAmplitude, 260, []timeRange{{time.Second, 4 * time.Second}, {5 * time.Second, 8 * time.Second}, {9 * time.Second, 12 * time.Second}}},
		{"do not split oversized remainder", 14 * time.Second, []timeRange{{0, time.Second}}, modulatedAmplitude, 260, nil},
		{"discard short remainders", 5 * time.Second, []timeRange{{2 * time.Second, 3 * time.Second}}, modulatedAmplitude, 110, nil},
		{"fully covered", 3 * time.Second, []timeRange{{0, 3 * time.Second}}, modulatedAmplitude, 260, nil},
		{"long touching", 3 * time.Second, []timeRange{{3 * time.Second, 4 * time.Second}}, modulatedAmplitude, 260, []timeRange{{0, 3 * time.Second}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pcm := make([]byte, int(tc.duration/sampleDuration)*2)
			for i := 0; i < len(pcm)/2; i++ {
				v := tc.amplitude(i / 320)
				if i%2 == 0 {
					v = -v
				}
				binary.LittleEndian.PutUint16(pcm[2*i:], uint16(v))
			}
			var got []timeRange
			err := rescueSpan(context.Background(), bytes.NewReader(pcm), tc.primary, timeRange{0, tc.duration}, tc.floor, func(r timeRange) error {
				got = append(got, r)
				return nil
			})
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("rescued=%v want=%v err=%v", got, tc.want, err)
			}
		})
	}
}

func modulatedAmplitude(frame int) int16 {
	if frame%50 < 15 {
		return 2000
	}
	return 100
}

type boundedPCMReader struct {
	io.ReaderAt
}

func (r boundedPCMReader) ReadAt(p []byte, off int64) (int, error) {
	if len(p) > 32000 {
		return 0, errors.New("unbounded PCM read")
	}
	return r.ReaderAt.ReadAt(p, off)
}

func TestRangeRMS(t *testing.T) {
	// Cross a read-block boundary and include a partial frame in RMS only.
	pcm := make([]byte, 32000)
	for i := 0; i < 321; i++ {
		pcm = binary.LittleEndian.AppendUint16(pcm, 1000)
	}
	r := timeRange{0, 16321 * sampleDuration}
	meanSquares := make([]float64, 51)
	ctx := context.Background()
	got, err := rangeRMS(ctx, boundedPCMReader{bytes.NewReader(pcm)}, r, meanSquares)
	want := 1000 * math.Sqrt(321.0/16321)
	if err != nil || math.Abs(got-want) > 1e-8 || meanSquares[50] != 1000000 || meanSquares[49] != 0 {
		t.Fatalf("rms=%v want=%v last mean squares=%v err=%v", got, want, meanSquares[49:], err)
	}
	if _, err := rangeRMS(ctx, bytes.NewReader(pcm[:len(pcm)-2]), r, nil); !errors.Is(err, io.EOF) {
		t.Fatalf("truncated range: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := rangeRMS(canceled, bytes.NewReader(pcm), r, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled range: %v", err)
	}
}

func TestQuietReplyFloor(t *testing.T) {
	for _, tc := range []struct {
		name      string
		low, high int16
		positive  int
		want      float64
	}{
		{"fallback", 1000, 1000, 19, 260},
		{"lower clamp", 100, 100, 20, 32768 * math.Pow(10, -50.0/20)},
		{"median in dB", 1000, 1600, 20, math.Sqrt(1000*1600) * math.Pow(10, -18.0/20)},
		{"upper clamp", 3000, 3000, 20, 260},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Include zero-energy ranges and a range crossing multiple read blocks.
			var pcm []byte
			var primary []timeRange
			for i := 0; i < 24; i++ {
				n := 320
				if i == 0 {
					n = 48000
				}
				start := time.Duration(len(pcm)/2) * sampleDuration
				v := int16(0)
				if i < tc.positive {
					v = tc.low
					if i >= tc.positive/2 {
						v = tc.high
					}
				}
				for j := 0; j < n; j++ {
					pcm = binary.LittleEndian.AppendUint16(pcm, uint16(v))
				}
				primary = append(primary, timeRange{start, time.Duration(len(pcm)/2) * sampleDuration})
			}
			got, err := quietReplyFloor(context.Background(), boundedPCMReader{bytes.NewReader(pcm)}, primary)
			if err != nil || math.Abs(got-tc.want) > 1e-8 {
				t.Fatalf("floor=%v want=%v err=%v", got, tc.want, err)
			}
		})
	}
}

func TestQuietVariantRescue(t *testing.T) {
	ctx := context.Background()
	pcm := make([]byte, 32000)
	var primary []timeRange
	for i := 0; i < 20; i++ {
		start := time.Duration(len(pcm)/2) * sampleDuration
		for j := 0; j < 320; j++ {
			pcm = binary.LittleEndian.AppendUint16(pcm, 1000)
		}
		primary = append(primary, timeRange{start, start + 20*time.Millisecond})
		pcm = append(pcm, make([]byte, 640)...)
	}
	pcm = append(pcm, make([]byte, 32000)...)
	start := time.Duration(len(pcm)/2) * sampleDuration
	quiet := voicedPCM(6400)
	for i := 0; i < len(quiet); i += 2 {
		binary.LittleEndian.PutUint16(quiet[i:], uint16(int16(binary.LittleEndian.Uint16(quiet[i:]))/12))
	}
	pcm = append(pcm, quiet...)
	pcm = append(pcm, make([]byte, 32000)...)
	variants := [][]timeRange{primary, primary[:19]}
	got, err := RescuePCMVariants(ctx, bytes.NewReader(pcm), int64(len(pcm)), 2, variants)
	if err != nil {
		t.Fatal(err)
	}
	for i, ranges := range variants {
		one, err := RescuePCMVariants(ctx, bytes.NewReader(pcm), int64(len(pcm)), 2, [][]timeRange{ranges})
		if err != nil || !reflect.DeepEqual(one[0], got[i]) || !reflect.DeepEqual(got[i][:len(ranges)], ranges) {
			t.Fatalf("variant %d: %v single=%v err=%v", i, got[i], one, err)
		}
		var found bool
		for _, r := range got[i][len(ranges):] {
			if r.Start <= start && r.End >= start+400*time.Millisecond {
				found = true
			}
		}
		if found != (i == 0) {
			t.Fatalf("variant %d quiet reply=%v spans=%v", i, found, got[i])
		}
	}
}

func TestHybridLongStreamParity(t *testing.T) {
	pcm := hybridFixture()
	cfg, track, dir, pidPath := fakeDecoder(t, pcm, false)
	cfg.VADProvider, cfg.WebRTCMode, cfg.SileroVADThreshold = "hybrid", 2, 1
	ctx := context.Background()
	want, err := DetectPCM(ctx, cfg, bytes.NewReader(pcm))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(want, []timeRange{{800 * time.Millisecond, 1620 * time.Millisecond}, {2100 * time.Millisecond, 5620 * time.Millisecond}, {6100 * time.Millisecond, 7020 * time.Millisecond}}) {
		t.Fatalf("unexpected rescue: %v", want)
	}
	for _, fail := range []bool{false, true} {
		if fail {
			decoder, newTrack, newDir, newPID := fakeDecoder(t, pcm, false)
			cfg.FFmpegPath, track, dir, pidPath = decoder.FFmpegPath, newTrack, newDir, newPID
		}
		var got []timeRange
		failure := errors.New("long rescue emit failed")
		err = StreamSpeechChunks(ctx, cfg, track, dir, func(chunk model.AudioChunk) error {
			checkWAV(t, chunk, pcm)
			got = append(got, timeRange{chunk.Start, chunk.Start + chunk.Duration})
			if chunk.Index != len(got) {
				t.Fatalf("index=%d", chunk.Index)
			}
			if fail && chunk.Duration > maxReplyDuration {
				return failure
			}
			return nil
		}, nil)
		if fail {
			if !errors.Is(err, failure) || !reflect.DeepEqual(got, want[:2]) {
				t.Fatalf("stream=%v want=%v err=%v", got, want[:2], err)
			}
		} else if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("stream=%v want=%v err=%v", got, want, err)
		}
		checkDecoderReaped(t, dir, pidPath)
	}
}

func TestHybridPrimaryCapPreserved(t *testing.T) {
	limit := config.LocalASRMaxAudioSeconds * time.Second
	pcm := make([]byte, int(limit/sampleDuration)*2+1024)
	cfg, track, dir, pidPath := fakeDecoder(t, pcm, true)
	cfg.VADProvider, cfg.WebRTCMode, cfg.SileroVADThreshold = "hybrid", 2, 0
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var got []timeRange
	err := StreamSpeechChunks(ctx, cfg, track, dir, func(chunk model.AudioChunk) error {
		checkWAV(t, chunk, pcm)
		got = append(got, timeRange{chunk.Start, chunk.Start + chunk.Duration})
		if chunk.Index != len(got) {
			t.Fatalf("index=%d", chunk.Index)
		}
		if len(got) == 1 {
			return os.WriteFile(filepath.Join(filepath.Dir(dir), "release"), nil, 0600)
		}
		return nil
	}, nil)
	want := []timeRange{{0, limit}, {limit, limit + 512*sampleDuration}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("cuts=%v want=%v err=%v", got, want, err)
	}
	checkDecoderReaped(t, dir, pidPath)
}

func TestRescueFailures(t *testing.T) {
	pcm := hybridFixture()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := RescuePCMVariants(ctx, bytes.NewReader(pcm), int64(len(pcm)), 2, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %v", err)
	}
	for _, size := range []int64{-2, 1, int64(len(pcm)) + 2} {
		if _, err := RescuePCMVariants(context.Background(), bytes.NewReader(pcm), size, 2, nil); err == nil {
			t.Fatalf("accepted invalid PCM size %d", size)
		}
	}
	if _, err := RescuePCMVariants(context.Background(), bytes.NewReader(pcm), int64(len(pcm)), 4, nil); err == nil {
		t.Fatal("accepted invalid mode")
	}
	if _, err := RescuePCMVariants(context.Background(), bytes.NewReader(pcm), int64(len(pcm)), 2, [][]timeRange{{{time.Second, 2 * time.Second}, {0, time.Second}}}); err == nil {
		t.Fatal("accepted unordered primary intervals")
	}
	cfg, track, dir, pidPath := fakeDecoder(t, append(pcm, 0), false)
	cfg.VADProvider, cfg.WebRTCMode = "hybrid", 2
	if _, err := SpeechChunks(context.Background(), cfg, track, dir); err == nil {
		t.Fatal("accepted malformed decoded PCM")
	}
	checkDecoderReaped(t, dir, pidPath)
	if ffmpeg, err := exec.LookPath("ffmpeg"); err == nil {
		dir := t.TempDir()
		cfg := config.Config{VADProvider: "hybrid", WebRTCMode: 2, FFmpegPath: ffmpeg}
		if _, err := SpeechChunks(context.Background(), cfg, model.AudioTrack{Path: filepath.Join(dir, "missing.wav")}, dir); err == nil {
			t.Fatal("accepted missing audio")
		}
	}
	if err := scanRescues(context.Background(), bytes.NewReader(pcm), int64(len(pcm))+2, 2, [][]timeRange{nil}, func(int, timeRange) error { return nil }); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated PCM: %v", err)
	}
}
