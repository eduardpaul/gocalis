# A wake word model of our own: LiveKit WakeWord 2

Status, 2026-12-23: "Ambrosio" is trained and measured for LiveKit and openWakeWord, on the same clips.
LiveKit is the choice: it hears more and costs less. The training kit is in
[tools/wakeword](../tools/wakeword/README.md), and gocalis runs the model with `kws.engine: livekit`.
Every node is set to it since that day. `living_room` has woken to real voices; the cameras and Telegram have not been
tried with them yet, and no recording of the house has tested the model.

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
| sherpa's spotter (2.5 false alarms/h) | 48.0% | 25.8% | 5.5% / 4.0% |

| at ≤0.1 false alarms/h | heard, room | heard, camera | near misses that fire, room / camera |
|---|---|---|---|
| **LiveKit standard** | **97.8%** | **97.5%** | 1.2% / 0.5% |
| LiveKit micro | 93.2% | 93.8% | 5.8% / 7.5% |
| openWakeWord | 74.5% | 70.0% | 2.0% / 2.5% |

In half of those wake word clips a command follows, but after a pause of 0.3 s. Said straight after the word, over
100 other mixes of the same test voices at the ≤0.5/h thresholds, LiveKit standard hears 99% in the room and 99%
through the camera, openWakeWord 87% and 79%, sherpa 45% and 29%. openWakeWord was trained with that pause too,
which `train.py` no longer leaves; it has not been trained again, as it would still cost more CPU.

What each costs on this Raspberry Pi 5: one thread, ONNX Runtime 1.24.4, the trained models.

| | CPU per second of audio, one node | four nodes | slowest steps (p95) | private memory | files |
|---|---|---|---|---|---|
| **LiveKit standard** | **41 ms** | 0.17 s | 5 ms | 16 MB | one, 7.4 MB |
| LiveKit micro | 23 ms | 0.09 s | 3 ms | 7 MB | one, 0.7 MB |
| openWakeWord | 65 ms | 0.26 s | 7 ms | 6 MB | three |
| sherpa's spotter | 60 ms | 0.23 s | 20 ms | 35 MB | four, and `keywords.txt` |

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

The runtime knows only `ai.WakeDetector` and `ai.WakeStream`. `ai.NewWakeDetector` picks the engine, and
`internal/ai/wakelivekit.go` is the new one, so `kws.verify`, `one_breath`, `asr_fallback`, `wake_in_call`,
the `wake` events and the `set` command are the same with both. The keys are in the
[README](../README.md#wake-word-the-engine).

- **One ONNX Runtime.** `github.com/yalue/onnxruntime_go` v1.27.0 speaks the API of ONNX Runtime 1.24, the
  version sherpa-onnx-go v1.13.3 bundles, and uses that copy. The Docker image needs nothing new.
- **One model for all nodes.** It is loaded once; each stream has its own state. The inputs and their shapes
  are read from the file.
- **After a detection the stream starts over.** The score stays high for several steps, so a detection
  `kws.verify` refuses would fire again 80 ms later.
- **A stream starts from the state after two seconds of silence**, as LiveKit's own runtimes do, not from
  zeros. `Reset`, which the runtime calls each time the node goes back to idle, returns to it.
- **A detection is reported 0.16 s after the network makes it.** The network is sure as the word ends; the
  spotter fires a median 0.16 s later, and the times in `kws.verify` and `kws.one_breath` were set for that.

  | 24 "Ambrosio" alone, 24 with a command | reported at once | 0.08 s later | **0.16 s later** | 0.24 s later |
  |---|---|---|---|---|
  | the check's recognizer wrote nothing (`reject_empty` refuses these) | 11 of 48 | 7 | **3** | 5 |
  | alone, but taken for one breath (no reply) | 5 of 24 | 1 | **1** | 1 |
  | with a command, taken for one breath | 24 of 24 | 24 | **24** | 24 |

- **The test** (`internal/ai/wakelivekit_test.go`) runs a tiny network that is in the repository. With
  `GOCALIS_WAKE_LIVEKIT=<model.onnx>` it also compares a trained model with the scores Python gives, which
  `tools/wakeword/reference.py` writes beside it.

In `tools/wakeeval`, the same 40 streams through both engines (before the 0.16 s): LiveKit heard 40, sherpa 30.
In the reverberant room it was 12 of 12 against 4. The voices are three of those the model was trained on, so
this shows that the flow works, not how well strangers are heard; the comparison above is for that.

When sherpa-onnx-go is updated, look at its ONNX Runtime: LiveKit found that 1.27.0 returns wrong
convolutions on arm64 unless `mlas.disable_kleidiai` is set. The test against Python's scores would show it.

### Order

1. Done: `living_room` alone on `engine: livekit`, then the other nodes (both 2026-12-23).
2. Real voices on the cameras and Telegram. If the network hears nearly everything there, the cameras can do
   without `asr_fallback`.
3. Recordings of the household, to choose the threshold and to train again if they show a gap.
4. Then sherpa's spotter, `keywords.txt` and its keys can go, and `engine` with them.
