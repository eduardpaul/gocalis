# Training a wake word

Trains a small model for one wake word ("Ambrosio") on synthesized Spanish speech, for
[openWakeWord](https://github.com/dscripka/openWakeWord). Why this engine, and how gocalis is to run
the model: [docs/openwakeword.md](../../docs/openwakeword.md).

Everything runs on the Raspberry Pi 5, without a GPU. Data, environments and models are kept outside
the repository, in `$WAKEWORD_HOME` (default `~/wakeword-training`).

```bash
cd tools/wakeword
./setup.sh && ./setup.sh --negatives     # once: 1.5 GB, and 17 GB of general audio
py="nice -n 19 taskset -c 2,3 $HOME/wakeword-training/venv-oww/bin/python"
export GOCALIS_DIR=$HOME/repos/gocalis   # only from a worktree, which has no models/

$py generate.py --size full     # speak the clips; continues where it stopped
$py train.py --size full        # features, then the classifier -> ambrosio/ambrosio-full.onnx
$py evaluate.py --size full     # against sherpa's spotter, on voices it never heard
```

Keep the `taskset`: this Pi also runs the house. With all four cores taken and memory short, the cameras
stalled and Zigbee2MQTT restarted (2026-12-22). `/tmp` is in memory here: put nothing big there.

The full run is long: about 7 hours to speak 25000 clips (1 s each), then some 4 hours
of features and training (reckoned from the pilot, not yet run). `--size smoke` runs the
whole path in minutes, to check a change; `pilot` (the default) gives a first idea. Neither is a model to use
(the smoke one hears nothing).
Clips that exist are kept whatever the size, so delete `ambrosio/clips/` after changing how they are made.
Feature files are kept in `ambrosio/features-<size>/`: delete that folder after changing the clips,
the household recordings or how `audio.py` makes a clip sound.

`ambrosio.yaml` holds the ways of saying the wake word, the near misses, the voices kept for the test,
and the sizes. A new wake word is a copy of it (`--config`).

## Recordings of the household

Synthesized voices get a model started; the people, microphones and television of the house make it
good, and only they tell which threshold to use. WAV files of any rate in:

| folder (in `$WAKEWORD_HOME/ambrosio/household/`) | what |
|---|---|
| `train/positive/` | one "Ambrosio" a file, starting at least 0.3 s before it and ending right after it: each person, near and far, through each microphone |
| `train/negative/` | ordinary sound of the rooms, any length, nobody saying it |
| `test/positive/`, `test/negative/` | the same, from another day; never trained on. An hour or more of `negative` |

`train.py` and `evaluate.py` use what is there. The recordings are of people at home: keep them out of git.

## What the clips go through

`audio.py` makes a clip sound as a node hears it: a room's reverberation, noise at -3 to 25 dB, a level
from quiet to loud, and for 4 in 10 a Tapo camera's microphone (8 kHz G.711). The wake word ends up to
240 ms before the window does, in 4 of 10 with a command already under way (`kws.one_breath`).
Must not fire: near misses, commands, the first half of the wake word, noise, Spanish books read aloud
(Multilingual LibriSpeech) and openWakeWord's 2000 h of general audio.

## microWakeWord

`setup.sh --mww` and `train_mww.py` train it on the same clips, to compare. It is not what gocalis is to use.
Without `setup.sh --mww-negatives` it is only a check that the environment works.

```bash
nice -n 19 taskset -c 2,3 ~/wakeword-training/venv-mww/bin/python train_mww.py --size pilot
```

## Licences

openWakeWord's code and Google's speech embedding are Apache 2.0. The general-audio features are
CC BY-NC-SA 4.0, so a model trained here is for non-commercial use: fine at home, not to be sold.
