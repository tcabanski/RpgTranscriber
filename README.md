# RpgTranscriber

Experimental work-in-progress tool for turning per-speaker RPG session recordings into SRT subtitles and Markdown transcripts, with campaign vocabulary from an Obsidian-style folder. Not a deployment guide, production service or drop-in replacement for nightly workflows.

## Requirements

- Go (version in `go.mod`); voice activity detection (VAD) runs in Go.
- `ffmpeg` and `ffprobe` on PATH.
- A recent GPU-capable llama.cpp `llama-server`, Qwen3-ASR model GGUF and matching audio projector (`mmproj` GGUF).

```sh
CGO_ENABLED=0 go build -o rpg-transcriber ./cmd/rpg-transcriber
```

## Local Qwen ASR server

Qwen3-ASR is the only supported transcription model family. Tested with direct Qwen3-ASR-1.7B Q8_0 GGUF and matching mmproj on llama.cpp **b13517**. Use your own local model files (example filenames below):

```sh
llama-server \
  -m Qwen3-ASR-1.7B-Q8_0.gguf --mmproj mmproj-Qwen3-ASR-1.7B-Q8_0.gguf \
  --host 127.0.0.1 --port 8080 \
  -ngl 99 -np 1 -c 4096 --temp 0 --no-cache-prompt --no-webui --offline
```

One server per GPU, each on its own port. The client uses modern multipart `POST /v1/audio/transcriptions`, not a chat endpoint. Audio is mono 16 kHz WAV in VAD clips of at most 60 seconds. Qwen supplies text, not word timestamps; subtitle timing is approximate, based on VAD clip boundaries.

Keep servers bound to `127.0.0.1`. One local server is enough. Optionally, run servers across three distinct machines you control, each listening on its own loopback port 8080. Run each SSH tunnel separately (e.g. in its own terminal); use only the tunnels you need. Replace the illustrative hostnames with your own machines, never a shared service:

```sh
ssh -N -o ExitOnForwardFailure=yes -L 127.0.0.1:18080:127.0.0.1:8080 gpu-host-1
ssh -N -o ExitOnForwardFailure=yes -L 127.0.0.1:18081:127.0.0.1:8080 gpu-host-2
ssh -N -o ExitOnForwardFailure=yes -L 127.0.0.1:18082:127.0.0.1:8080 gpu-host-3
```

Set `QWEN_ASR_URLS` in the local config to match the servers actually running (one worker per URL). Examples for one, two or three forwarded servers, respectively:

```ini
QWEN_ASR_URLS=http://127.0.0.1:18080
QWEN_ASR_URLS=http://127.0.0.1:18080,http://127.0.0.1:18081
QWEN_ASR_URLS=http://127.0.0.1:18080,http://127.0.0.1:18081,http://127.0.0.1:18082
```

## Run locally

From the repository root, create an isolated workspace with synthetic campaign metadata. Config paths are relative to the config file, not the shell's current directory.

```sh
umask 077
mkdir -p run-local/{work,recordings,output/session-1}
camp='run-local/vault/RPG/Campaigns/1 Monday - Example Quest'
mkdir -p "$camp"
cp configs/example.conf run-local/local.conf
cat > "$camp/Cast.md" <<'EOF'
# Example Hero
Discord: example_hero
Name: Example Player
EOF
cat > "$camp/Glossary.md" <<'EOF'
# Glossary
Crystal Keep
EOF
```

Supply your own consented sample at `run-local/recordings/session.zip`, containing separate FLAC tracks named for the Cast's Discord labels (e.g. `example_hero.flac` or `1-example_hero.flac`). Update Cast for every included speaker. This example uses the local server on port 8080. Use a dedicated output directory per run: the progress receipt and stop marker are shared within that directory.

Use the same positive `--session` (required) and, if specified, `--glossary-limit` in all three commands. Session vocabulary is selected from Cast, Glossary, available prep notes and earlier session notes. The glossary selection defaults to 35 terms, but local ASR keeps only the prefix fitting both 32 terms and 1,024 UTF-8 bytes (including comma-space separators). Candidate context over 16 KiB or invalid UTF-8 is rejected. These are conservative client-side limits, not a tokenizer or server context guarantee.

```sh
./rpg-transcriber glossary preview --config run-local/local.conf \
  --campaign '1 Example Quest' --session 1
./rpg-transcriber diagnose --config run-local/local.conf \
  --campaign '1 Example Quest' --session 1 \
  --audio-zip run-local/recordings/session.zip
./rpg-transcriber generate --config run-local/local.conf \
  --campaign '1 Example Quest' --session 1 \
  --audio-zip run-local/recordings/session.zip \
  --out-srt run-local/output/session-1/session.srt
```

Open the printed live dashboard URL in a local browser during generation. The dark dashboard shows each track's Character and Discord identity in compact desktop rows; `No match` is a display state, not a bypass of the strict unmatched-track error. No text returned (`empty_chunks`) counts successful blank results, which may mean silence or missed speech. Glossary echoes filtered (`glossary_echoes`) counts suppressed vocabulary echoes, not failures. Failed clips (`skipped_chunks`) counts failed requests skipped after retries or fallback, leaving transcription gaps; check error or review records. Failed attempts and retries are counted separately. `--progress-addr 127.0.0.1:0` (default) selects a free random port; a fixed loopback port is also supported. No remote dashboard access is supported. During speech detection, time remaining and finish estimates are provisional once a timing sample is available; no ETA is shown when progress is stale. Live updates use SSE at `/events`, with JSON snapshots at `/api/progress`. The final `transcription-progress.json` receipt is written on exit alongside the output and may contain sensitive session details. Successful runs produce `.srt` and `.notes-transcript.md` files.

Request a graceful stop from another terminal, even before the receipt exists:

```sh
./rpg-transcriber stop --progress run-local/output/session-1/transcription-progress.json
```

## Other options

- `VAD_PROVIDER=silero` (default, [zserge/govad](https://github.com/zserge/govad)) or `hybrid`: `SILERO_VAD_THRESHOLD=0.35`, `VAD_MIN_SPEECH_MS=64` by default. `VAD_PROVIDER=webrtc` ([rolandhe/go-vad](https://github.com/rolandhe/go-vad)) defaults to `VAD_MIN_SPEECH_MS=100`. `WEBRTC_MODE=0`–`3` sets aggressiveness (default `2`), including hybrid rescue. All providers default to `VAD_MIN_SILENCE_MS=500` and `VAD_SPEECH_PAD_MS=200`. Explicit settings override these defaults.
- Hybrid preserves streaming Silero cuts, then runs WebRTC once on the same decoded PCM with 100 ms minimum speech, 500 ms minimum silence and 200 ms padding. Isolated padded replies up to 2.5 seconds still qualify at RMS ≥260 (approximately -42 dBFS); replies of at least 400 ms may qualify at a lower floor, 18 dB below the median positive padded Silero range RMS in dBFS, clamped to -50 dBFS through RMS 260. Replies qualifying only at the lower floor must also have at least four consecutive complete 20 ms frames with RMS at least half the padded reply RMS, to reject isolated impulses. At least 20 positive primary ranges are required, otherwise the floor stays at 260. For longer WebRTC spans, all padded Silero ranges are subtracted. Each uncovered piece longer than 2.5 seconds and at most 10 seconds must have RMS ≥260, a 90th percentile at least 4 dB above the median of complete 20 ms frame levels, and at least 8 consecutive frames within 15 dB below the 90th percentile (or louder). Oversized pieces are not split. Final output is chronological.
- `VAD_CONCURRENCY` defaults to `min(GOMAXPROCS, 8)`, capped by track count. Set a positive integer to override it. By default each track uses a single ffmpeg decode; cuts are produced incrementally before EOF. The per-track PCM scratch spool needs about 32 kB/sec of audio in the work directory.
- `AUDIO_PREPROCESS=none` (default) leaves audio unchanged. Opt-in `highpass-rms` is Silero-only: first scan the unfiltered track with the normal chunk settings (including the 60-second cap), without emitting chunks. Decode again with an 80 Hz high-pass before resampling to mono 16 kHz PCM. Measure RMS dBFS on filtered PCM within the original cuts of at least 1.5 seconds, ignoring silent windows. Boost toward a median of -16 dBFS by 0–12 dB (no eligible windows means no boost); positive gain uses FFmpeg double-precision volume and a latency-compensated -1 dBFS limiter without auto-level. The final Silero scan and WAVs use that processed PCM, preserving source offsets and duration. This delays the first chunk until preprocessing finishes, requires two Silero scans and two source decodes plus an optional gain/limiter pass, and uses up to 64 kB/sec of private temporary PCM per track, cleaned up on completion or failure.
- `TRANSCRIPTION_RETRY_ATTEMPTS` (default 2) and `TRANSCRIPTION_MAX_CHUNK_FAILURES_PER_SERVER` (default 3) control retries and endpoint health. `TRANSCRIPTION_TRACE=true` writes a scheduler trace.
- Transcription safeguards suppress exact glossary prompt echoes and implausibly fast full or near-full reordered glossary copies without requesting an alternate. Other suspicious results identified by quiet audio/text density or glossary content trigger an unprompted alternate transcription when a prompt was used, preserving the raw readings for inspection. Extreme repetitions, dense glossary hallucinations in quiet audio, and results with at least 16 words at more than 16 words/second are marked `[unclear]`; low audio level alone does not change the transcript.
- Optional contextual review is advisory only, off by default. It requires a separate local text model server supporting `/v1/chat/completions` and the review JSON protocol. It never rewrites the transcript. No credentials are used; the server must listen on an explicit loopback IP (e.g. `127.0.0.1`).

```ini
CONTEXT_REVIEW_ENABLED=true
CONTEXT_REVIEW_BASE_URL=http://127.0.0.1:8081/v1
CONTEXT_REVIEW_SCAN_MODEL=local-review-model
CONTEXT_REVIEW_MODEL=local-review-model
```

Narrow English gameplay cues nominate clear self-corrections, unfinished tactical phrases and conflicting ranks of the same condition for dense review, even without a scan hit or prior flag. These cues only nominate candidates; they do not detect all transcription errors. Recommendations preserve final explicit decisions and all transcript evidence; unresolved readings are for human review.

Replace the illustrative model IDs with those served locally. Review failure leaves completed speech outputs intact; review evidence and recommendations live in the private work directory. Retired configuration keys are rejected; use `configs/example.conf` as the starting point.

## VAD comparison

Compare VAD on the same raw mono 16 kHz signed 16-bit little-endian PCM input. Supply a local, consented track and reference windows as a JSON array of `{ "start": 1.2, "end": 1.8 }` objects, with times in seconds relative to the PCM start.

```sh
ffmpeg -i track.flac -ac 1 -ar 16000 -f s16le track.pcm
go run ./cmd/vadbench -pcm track.pcm -runs 1 -references words.json
```

The benchmark compares five Silero settings (threshold/minimum speech in ms): 0.5/100, 0.5/64, 0.4/64, 0.35/64 and 0.3/64, all with 500 ms minimum silence and 200 ms padding. Add `-hybrid` to include WebRTC rescue.

## Privacy and dependencies

Record only with consent. Keep recordings, archives, campaign files, work files (including PCM spools and raw ASR results), progress receipts, transcripts and model files private and out of version control. Loopback and SSH forwards are not a guarantee of privacy on the inference host. Review outputs before sharing; this snapshot is experimental.

Upstream dependencies and license information: [llama.cpp](https://github.com/ggml-org/llama.cpp/blob/master/LICENSE), [Qwen3-ASR](https://github.com/QwenLM/Qwen3-ASR), [FFmpeg](https://ffmpeg.org/legal.html), [govad license](https://github.com/zserge/govad/blob/main/LICENSE), [go-vad license](https://github.com/rolandhe/go-vad). See `go.mod` for pinned Go dependencies and the model distributor for GGUF/projector terms.

## License

Copyright (c) 2026 Tom Cabanski.

RpgTranscriber is free software. You may redistribute it and modify it under the terms of the [GNU General Public License, version 2 only](LICENSE) (`GPL-2.0-only`). It comes without any warranty. See [Third-party notices](THIRD_PARTY_NOTICES.md) for dependency licenses and external tool and model terms.
