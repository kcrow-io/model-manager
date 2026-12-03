# Fixed model test executor

`Run(context.Context, Request) (Report, error)` is the independent stdlib-only
entry point. Kubernetes authorization, engine startup/readiness polling, total
execution deadline, result submission, and continuous online Pod identity
watching belong to the caller. `TargetGuard` additionally runs before and after
every HTTP request. Each request has a deadline (default two minutes). Requests
never follow redirects. No API/controller package is imported.

## Closed support matrix

Only exact engine version `v0.32.0` is accepted. `SupportMatrix()` returns copies
of the explicit rows. Unknown versions, protocols, modalities and joint-modal
combinations fail validation before any HTTP request; text-only success cannot
stand in for untested audio/image combinations.

| Engine | Task | Protocol | Input → output | Endpoint | Streaming |
| --- | --- | --- | --- | --- | --- |
| vllm | TextGeneration | OpenAIChat | Text → Text | /v1/chat/completions | SSE |
| vllm | TextGeneration | OpenAICompletion | Text → Text | /v1/completions | SSE |
| vllm | Embedding | OpenAIEmbedding | Text → Embedding | /v1/embeddings | no |
| vllm | Rerank | Rerank | Text → Text | /rerank | no |
| vllm | ASR | OpenAITranscription | Audio → Text | /v1/audio/transcriptions | no |
| vllm-omni | TextGeneration | OpenAIChat | Text → Text | /v1/chat/completions | SSE |
| vllm-omni | ImageGeneration | OpenAIImage | Text → Image | /v1/images/generations | no |
| vllm-omni | TTS | OpenAISpeech | Text → Audio | /v1/audio/speech | no |

Pinned upstream evidence (interface existence, not real inference validation):

- [vLLM router registration](https://github.com/vllm-project/vllm/blob/v0.32.0/vllm/entrypoints/launchers/api_server/routers.py)
- [embedding](https://github.com/vllm-project/vllm/blob/v0.32.0/vllm/entrypoints/pooling/embed/api_router.py), [rerank](https://github.com/vllm-project/vllm/blob/v0.32.0/vllm/entrypoints/pooling/scoring/api_router.py), [transcription](https://github.com/vllm-project/vllm/blob/v0.32.0/vllm/entrypoints/speech_to_text/transcription/api_router.py)
- [Omni chat, image and speech routes](https://github.com/vllm-project/vllm-omni/blob/v0.32.0/vllm_omni/entrypoints/openai/api_server.py)
- [Omni speech request formats](https://github.com/vllm-project/vllm-omni/blob/v0.32.0/vllm_omni/entrypoints/openai/protocol/audio.py)

Images explicitly request one base64 PNG and fully decode PNG/JPEG; URL outputs
are not fetched. TTS explicitly requests non-streaming WAV and validates the
entire PCM16 RIFF container, channels, rate, alignment, nonempty samples and
optional assertions. Other codecs are outside this executor contract, not a
claim that the engine/model cannot support them. Joint modalities, video,
realtime/WebSocket, perceptual image/TTS quality and arbitrary engine versions
are explicitly not covered.

`builtin-v1` inputs are compiled into the tool. The short ASR sample is fixed
synthesized “Hello world”, generated with eSpeak 1.48.15:
`espeak -w hello.wav -s 140 'Hello world'`. Runtime execution never invokes a
synthesizer. It checks transcription validity, not correctness against the phrase.

## Dataset and score contract

JSONL uses `schemaVersion: "mtest/v1"`; each row has `input` or relative
`audioPath`, optional `task`, and `reference` and/or `references`. Empty reference
strings are valid; absence of references is invalid. Audio paths resolve from
the dataset mount root, not from the JSONL file's directory. Paths reject absolute
names, parent components, backslashes and symlinks; `os.Root` confines opens even
under concurrent replacement. Files must be regular and are never written.

Normalization `unicode-lower-whitespace-v1` uses Go Unicode lowercase, collapses
Unicode whitespace, preserves punctuation and performs no locale/NFKC mapping.
EM compares normalized strings. F1 uses whitespace evaluation tokens with
multiset overlap; both empty answers score 1, exactly one empty scores 0. Each
metric independently chooses the best reference. These are not model tokens.

ASR CER counts normalized Unicode code points excluding whitespace; WER counts
whitespace-delimited words. Both use Levenshtein distance. Multiple ASR references
choose the minimum sum of character and word edits, ties favor the first.
Corpus counts are micro-aggregated. Empty references add insertion edits but
zero denominator; an entirely empty reference corpus has absent CER/WER and
explicit empty-reference counts. Scores have no passing thresholds.

Limits: 32 MiB JSONL, 1 MiB line, 10,000 rows, 16 references per row,
4,096 code points per evaluated text/reference, 16 MiB per audio file,
64 MiB total observed dataset bytes. The manifest hashes sorted normalized
paths, lengths and SHA256 values of observed files. A final reread detects
ordinary changes; this does not claim an atomic storage snapshot.

## Performance and report contract

Tasks run sequentially. Quality/performance add a visible minimal-request
dependency, never silently run an entire extra quality check. A failed minimal
request skips its dependents but does not stop unrelated tasks. Startup without
complete caller-supplied evidence is `NotObserved`, not fabricated success.

Performance supports 1–128 workers and exactly one of count (1–100,000) or
duration (up to 24h, with a hard 100,000-request safety cap; reaching the cap
before duration produces an explicit incomplete performance check). No warmup; the measured window includes worker startup and
all request completion. Completed includes failures and timeouts; all attempted
requests enter end-to-end nearest-rank latency percentiles. Success rate and
failed/timeout counts are separate. Throughput is completed/window. Tokens/s
requires reliable usage on every successful text request; no character estimate.
First-content latency ignores role/empty deltas. Vectors/images and audio
seconds are separate units; audio real-time factor is wall seconds/audio seconds.
Online results are marked nonexclusive.

HTTP responses are bounded at 16 MiB; SSE lines at 1 MiB. SSE requires complete
blank-line-delimited events, a finish reason, real content and `[DONE]`; errors
are never content. Missing engine usage and undeclared embedding dimensions
remain explicit observations rather than guessed values.

Reports contain execution identity and tool version, structured per-check errors,
and completeness/saved flags. `WriteReport` uses a private temporary file, fsync,
atomic rename, directory sync, default 4 MiB/hard maximum 16 MiB. Oversize output
fails without overwriting an older report. The caller supplies an existing
per-test report mount; unsafe destinations are rejected. `WriteLog` atomically
publishes at most 1 MiB with an explicit truncation return value; callers must
redact supplied diagnostic streams. `Run` never logs response bodies, credentials,
transport error URLs or dataset contents as diagnostics.

Tests use in-memory HTTP RoundTripper responses and literal response bytes;
no mock server, sockets, GPU or real inference are involved.
