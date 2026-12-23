# A wake word model of our own: LiveKit WakeWord 2

Status, 2026-12-23: "Ambrosio" is trained and measured for LiveKit and openWakeWord, on the same clips.
LiveKit is the choice: it hears more and costs less. The training kit is in
[tools/wakeword](../tools/wakeword/README.md); the Go inference is proven in a throwaway program.
Nothing in gocalis runs it yet.

## Why replace sherpa's spotter

- **It does not know the word.** It is an English model that hears "Ambrosio" through 18 English
  spellings (`keywords.txt`). In the living room it fired 16 times from 14 to 22 December and
  `kws.verify` let 2 stand: 7 were refused as something else, 7 because the recognizer heard nothing.
  On the two cameras it did not fire once (how often somebody said it there is not known).
- **It is where gocalis crashes.** 5 native crashes in the same 8 days (heap corruption, a segmentation
  fault, an ONNX Runtime assertion), every one inside the spotter's `Decode` or `AcceptWaveform`.
  Corrupted memory can be noticed far from its cause, so this does not prove the spotter guilty;
  it is the first suspect, and taking it out is the test.

## The comparison

Both learned from the same 2,938 wake words and 3,000 near misses and commands, in Spanish, each with its
own recipe (openWakeWord: 50,000 steps and 2,000 h of general audio; LiveKit: 5,000 steps on its pretrained
encoder). They are tested on voices neither has heard: 400 wake words and 400 near misses, each in a room
and through a camera's 8 kHz microphone, with 3 to 20 dB of noise. False alarms are counted over 10 h of
Spanish read aloud and 4.1 h of AudioSet (music, television, chores). A threshold means something else in
each engine, so they are compared at the same false alarms per hour. All before any `kws.verify`.

| at ≤0.5 false alarms/h | heard, room | heard, camera | near misses that fire, room / camera |
|---|---|---|---|
| **LiveKit standard** | **99.2%** | **99.0%** | 1.5% / 1.2% |
| LiveKit micro | 97.2% | 96.8% | 9.0% / 10.5% |
| openWakeWord | 91.8% | 88.5% | 6.5% / 8.0% |
| sherpa now (2.5 false alarms/h) | 48.0% | 25.8% | 5.5% / 4.0% |

| at ≤0.1 false alarms/h | heard, room | heard, camera | near misses that fire, room / camera |
|---|---|---|---|
| **LiveKit standard** | **97.8%** | **97.5%** | 1.2% / 0.5% |
| LiveKit micro | 93.2% | 93.8% | 5.8% / 7.5% |
| openWakeWord | 74.5% | 70.0% | 2.0% / 2.5% |

What each costs on this Raspberry Pi 5: one thread, ONNX Runtime 1.24.4, the trained models.

| | CPU per second of audio, one node | four nodes | slowest steps (p95) | private memory | files |
|---|---|---|---|---|---|
| **LiveKit standard** | **41 ms** | 0.17 s | 5 ms | 16 MB | one, 7.4 MB |
| LiveKit micro | 23 ms | 0.09 s | 3 ms | 7 MB | one, 0.7 MB |
| openWakeWord | 65 ms | 0.26 s | 7 ms | 6 MB | three |
| sherpa now | 60 ms | 0.23 s | 20 ms | 35 MB | four, and `keywords.txt` |

How far to trust it: every voice is synthetic, and only clips gocalis's recognizer understands are used, so
real people will be heard less often than this. With 400 clips a figure is good to about ±3 points near 90%
and ±1.5 near 99%; at 0.1 an hour a threshold hangs on one or two alarms. Each engine was trained once. The
gap between the two is much larger than any of that. The threshold for the house needs recordings of the house.

**Standard, not micro.** Micro costs half as much CPU, but lets through about six times as many near misses, and each
one makes `kws.verify` run the recognizer. With four nodes the difference is 0.08 s of one core per second, about
2% of this Pi. Micro also needs its log-mel worked out in Go. It is the one to go back to if CPU runs short:
it still hears more than openWakeWord at a third of its cost.

microWakeWord is out: it is made for microcontrollers, and needs TensorFlow Lite and a C audio front end.

## How it fits in gocalis

The runtime knows only `ai.WakeDetector` and `ai.WakeStream` (`internal/ai/wake.go`). A second
implementation of those two is the whole integration: `kws.verify`, `one_breath`, `asr_fallback`,
`wake_in_call`, the `wake` events and the `set` command stay as they are.

Proven in a throwaway Go program with the trained standard model:

- `github.com/yalue/onnxruntime_go` v1.27.0 speaks the API of ONNX Runtime 1.24, the version
  sherpa-onnx-go v1.13.3 bundles, and uses that copy: one library in the process, nothing new in the
  Docker image.
- The scores are Python's to 3e-8, over 382 steps, and it costs the same 41 ms.
- Four streams at once on one shared model gave the scores of one alone. Today each node loads a
  spotter of its own.

### Per node

```yaml
kws:
  enabled: true
  engine: livekit                   # or sherpa, until every node has moved
  model: ./models/wake/ambrosio.onnx
  keyword: AMBROSIO                 # what the events and verify.phrases call it
  threshold: 0.5
```

`encoder`, `decoder`, `joiner`, `tokens` and `keywords_file` are then sherpa's keys only.

### What to write

1. `internal/ai/wakelivekit.go`: the detector. Each 80 ms: 1,280 samples (-1 to 1) and the state tensors
   in, the score and the new state out. The inputs and their shapes are read from the model. The model is
   loaded once per process and shared; the state belongs to the stream.
2. `ai.NewWakeDetector(cfg, threads)`, which picks the engine, in place of the five calls to
   `NewSherpaONNXWakeDetector` (runtime, `cmd/main.go` twice, `tools/wakeeval` twice).
3. Config: the keys above, their validation and `ValidateModelFiles`.
4. Tests: the detector against scores saved from Python, and the integration tests in
   `internal/runtime` on the new engine.

### Three things to get right

- **After a detection the score stays high** for several steps, where sherpa resets. The stream has to
  start over, or a detection refused by `kws.verify` fires again 80 ms later.
- **`Reset` must leave the state after two seconds of silence**, worked out once and copied, not zeros:
  LiveKit's own runtimes start that way. The runtime resets the stream each time the node goes back to idle.
- **`one_breath` counts from the detection.** `wakeflow.FollowSkip` (0.3 s) and `FollowWindow` (1 s) are
  set for sherpa, which fires 0.21 s after the end of the word (median). LiveKit fires 0.01 s after it, so
  both have to be measured again.

When sherpa-onnx-go is updated, look at its ONNX Runtime: LiveKit found that 1.27.0 returns wrong
convolutions on arm64 unless `mlas.disable_kleidiai` is set. The test against Python's scores would show it.

### Order

1. The detector behind `kws.engine`, tried on `living_room` alone.
2. Recordings of the household, to choose the threshold and to train again if they show a gap.
3. The other nodes. Then sherpa's spotter, `keywords.txt` and its keys can go, and `engine` with them.
