# Training a wake word

Trains a small model for one wake word ("Ambrosio") on synthesized Spanish speech, for
[LiveKit WakeWord 2](https://github.com/livekit/livekit-wakeword), and for
[openWakeWord](https://github.com/dscripka/openWakeWord) to compare. Why LiveKit, and how gocalis
runs the model: [docs/wake-word-engine.md](../../docs/wake-word-engine.md).

The clips are spoken on the Raspberry Pi 5; LiveKit trains on a Colab GPU. Data, environments and models are
kept outside the repository, in `$WAKEWORD_HOME` (default `~/wakeword-training`).

```bash
cd tools/wakeword
./setup.sh                               # once: 1.5 GB
py="nice -n 19 taskset -c 2,3 $HOME/wakeword-training/venv-oww/bin/python"
export GOCALIS_DIR=$HOME/repos/gocalis   # only from a worktree, which has no models/

$py generate.py --size compare   # speak the clips; continues where it stopped
./colab.sh compare               # -> ambrosio/ambrosio-compare-livekit.onnx and -livekit_micro.onnx
./setup.sh --home                # once, for evaluate.py: 2 GB
$py evaluate.py --size compare --model ~/wakeword-training/ambrosio/ambrosio-compare-livekit.onnx
```

To use a model, copy it to gocalis's `models/wake/` and set `kws.engine: livekit` on a node
([README](../../README.md#wake-word-the-engine)). `reference.py` writes the scores Python gives for a clip
beside the model, which gocalis's test compares with its own (`GOCALIS_WAKE_LIVEKIT=<model.onnx> go test ./internal/ai`).

`colab.sh` opens a T4, trains, brings the models back and stops the session, also when it fails; check with
`colab sessions`. It takes about 75 minutes and 1.5 compute units. It needs no LiveKit account:
`train_livekit.py` writes our clips in the format LiveKit's trainer reads, in place of the speech it would
buy from its cloud.

Keep the `taskset`: this Pi also runs the house. With all four cores taken and memory short, the cameras
stalled and Zigbee2MQTT restarted (2026-12-22). `/tmp` is in memory here: put nothing big there.
Evaluating 14 h of audio takes hours on two cores of the Pi and 25 minutes on Colab's 8 (`colab new --high-mem`).

`--size smoke` runs the whole path in minutes, to check a change; its model hears nothing. Clips that exist
are kept whatever the size, so delete `ambrosio/clips/` after changing how they are made.

`ambrosio.yaml` holds the ways of saying the wake word, the near misses, the voices kept for the test,
and the sizes. A new wake word is a copy of it with another `name`: `--config <file>`, and for Colab
`./colab.sh compare 5000 <file>`. `evaluate.py`'s sherpa row still listens for gocalis's `keywords.txt`.

## Recordings of the household

Synthesized voices get a model started; the people, microphones and television of the house make it
good, and only they tell which threshold to use. WAV files of any rate in:

| folder (in `$WAKEWORD_HOME/ambrosio/household/`) | what |
|---|---|
| `train/positive/` | one "Ambrosio" a file, starting at least 0.3 s before it and ending right after it: each person, near and far, through each microphone |
| `train/negative/` | ordinary sound of the rooms, any length, nobody saying it |
| `test/positive/`, `test/negative/` | the same, from another day; never trained on. An hour or more of `negative` |

`train.py` (openWakeWord) and `evaluate.py` use what is there; `train_livekit.py` does not yet. The recordings are of people at home: keep them out of git.

## openWakeWord

`setup.sh --negatives` (17 GB of general audio) and then `train.py --size compare` train it on the same clips,
with or without a GPU. It keeps its features in `ambrosio/features-<size>/`: delete that folder after changing
the clips, the recordings or how `audio.py` makes a clip sound.

`audio.py` makes a clip sound as a node hears it: a room's reverberation, noise at -3 to 25 dB, a level
from quiet to loud, and for 4 in 10 a Tapo camera's microphone (8 kHz G.711). The wake word ends up to
240 ms before the window does, in 4 of 10 with a command already under way (`kws.one_breath`).
Must not fire: near misses, commands, the first half of the wake word, noise, Spanish books read aloud
(Multilingual LibriSpeech) and the general audio. `evaluate.py` uses the same rooms for every engine;
LiveKit's training has its own augmentation.

## Licences

LiveKit WakeWord's code and encoders are Apache 2.0. openWakeWord's code and Google's speech embedding too, but
its general-audio features are CC BY-NC-SA 4.0, so a model trained with them is for non-commercial use.
