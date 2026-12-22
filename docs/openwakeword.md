# A wake word model of our own: openWakeWord

Status, 2026-12-22: the training kit is built ([tools/wakeword](../tools/wakeword/README.md)) and the
Go inference is proven in a throwaway program. Nothing in gocalis runs it yet.

## Why replace sherpa's spotter

- **It does not know the word.** It is an English model that hears "Ambrosio" through 18 English
  spellings (`keywords.txt`). In the living room it fired 16 times from 14 to 22 December and
  `kws.verify` let 2 stand: 7 were refused as something else, 7 because the recognizer heard nothing.
  On the two cameras it did not fire once (how often somebody said it there is not known).
- **It is where gocalis crashes.** 5 native crashes in the same 8 days (heap corruption, a segmentation
  fault, an ONNX Runtime assertion), every one inside the spotter's `Decode` or `AcceptWaveform`.
  Corrupted memory can be noticed far from its cause, so this does not prove the spotter guilty;
  it is the first suspect, and taking it out is the test.

## Which engine

| | openWakeWord | microWakeWord | LiveKit WakeWord 2 |
|---|---|---|---|
| What is trained | a small classifier on Google's frozen speech embedding | the whole network | fine-tunes LiveKit's encoder |
| Training here (Pi 5, no GPU) | yes | installs and runs, but slow; its authors call a usable model "very difficult" | no: needs CUDA or Apple silicon |
| Runtime in gocalis | ONNX, on the library sherpa already brings | TensorFlow Lite and a C audio front end, both new | ONNX, one file |
| CPU on this Pi, one node | 73 ms per second of audio | not measured | about 55 ms |
| Spanish | with Spanish voices of ours | the same | yes, voices from its cloud |
| Needs an outside account | no | no | LiveKit Cloud, to synthesize speech |

**openWakeWord**: it can be trained and run with what is here, and recordings of the household can be
added and the model retrained at home.

microWakeWord is made for microcontrollers. Its strength, very little CPU, is not what is missing here
(the spotter costs 67 ms per second of audio today).

LiveKit WakeWord 2 is the one to try if openWakeWord falls short. In LiveKit's own benchmark it hears 89%
of wake words at 0.5 false alarms an hour against openWakeWord's 46%; that is the vendor's benchmark, on
one English phrase and with test voices from the service it trains on. It would fit behind the same
`kws.engine` setting.

## How it fits in gocalis

The runtime knows only `ai.WakeDetector` and `ai.WakeStream` (`internal/ai/wake.go`). A second
implementation of those two is the whole integration: `kws.verify`, `one_breath`, `asr_fallback`,
`wake_in_call`, the `wake` events and the `set` command stay as they are.

Proven in a throwaway Go program, with sherpa's spotter running beside it in the same process:

- `github.com/yalue/onnxruntime_go` v1.27.0 speaks the API of ONNX Runtime 1.24, the version
  sherpa-onnx-go v1.13.3 bundles. Asked for `libonnxruntime.so` by name it gets the copy already loaded:
  one library in the process, nothing new in the Docker image.
- The scores are Python's to 1.5e-7, over 382 steps. With the pilot model below it fired on 4 of 4 "Ambrosio,
  enciende la luz" and on none of 8 other phrases.
- Four streams on one shared set of models gave the same scores as one alone. Today each node loads a
  spotter of its own.

### Per node

```yaml
kws:
  enabled: true
  engine: openwakeword              # or sherpa
  model: ./models/wake/ambrosio.onnx
  features_dir: ./models/openwakeword   # melspectrogram.onnx, embedding_model.onnx
  keyword: AMBROSIO                 # what the events and verify.phrases call it
  threshold: 0.5                    # chosen with evaluate.py
```

`encoder`, `decoder`, `joiner`, `tokens` and `keywords_file` are then sherpa's keys only.

### What to write

1. `internal/ai/wakeoww.go`: the detector. Each 80 ms: 1760 samples to the melspectrogram (`x/10 + 2`),
   the last 76 frames to the embedding, the last 16 embeddings to the classifier. Models loaded once
   per process and shared; buffers per stream.
2. `ai.NewWakeDetector(cfg, threads)`, which picks the engine, in place of the five calls to
   `NewSherpaONNXWakeDetector` (runtime, `cmd/main.go` twice, `tools/wakeeval` twice).
3. Config: the keys above, their validation and `ValidateModelFiles`.
4. Tests: the detector against scores saved from Python, and the integration tests in
   `internal/runtime` on the new engine.

### Three things to get right

- **After a detection the score stays high** for several steps, where sherpa resets. The stream has to
  start over, or a detection refused by `kws.verify` fires again 80 ms later.
- **`Reset` must leave the state of a silent room**, worked out once and copied, not zeros. The runtime
  resets the stream each time the node goes back to idle, and zeros are nothing the model was trained on.
- **`one_breath` counts from the detection.** `wakeflow.FollowSkip` (0.3 s) and `FollowWindow` (1 s) are
  set for when sherpa fires. See the times below before trusting them with this engine.

When sherpa-onnx-go is updated, look at its ONNX Runtime: LiveKit found that 1.27 returns wrong
convolutions on arm64 unless `mlas.disable_kleidiai` is set. The test against Python's scores would show it.

### Order

1. Train the full model and measure it with recordings of the household.
2. The detector behind `kws.engine`, tried on `living_room` alone. The cameras keep `asr_fallback`.
3. The other nodes. Then sherpa's spotter, `keywords.txt` and its keys can go.

## First measurement: the pilot

2026-12-22, `--size pilot`: 500 clips of the wake word (the full model gets 12000). The clips it is tested
on are from voices it never heard, with room and noise; sherpa's spotter hears the same audio, as
configured today (18 spellings, threshold 0.25), before any `kws.verify`.

| | pilot ≥0.5 | ≥0.8 | ≥0.9 | sherpa now |
|---|---|---|---|---|
| wake words heard, in a room (100 clips) | 86% | 80% | 78% | 52% |
| wake words heard, through a camera's 8 kHz microphone (100) | 79% | 73% | 63% | 32% |
| near misses that fire, room / camera (100 each) | 8% / 9% | 8% / 8% | 8% / 7% | 8% / 5% |
| false alarms in 1 h of Spanish read aloud | 2 | 2 | 0 | 4 |
| fires after the end of the word, median | -0.04 s | | | 0.20 s |

How far to trust it: every voice is synthetic, and only clips gocalis's recognizer understands are used.
With 100 clips a figure is good to about ±10 points, and one hour is too little for a false alarm
rate. It says the approach works, not which threshold to use.

It fires about a quarter of a second earlier than sherpa, often on the last syllable. For
`kws.verify` that is harmless (it waits 0.4 s more). For `one_breath` the end of the name now falls within
`FollowSkip`, with less to spare, and `FollowWindow` closes sooner after it: measure both again.
