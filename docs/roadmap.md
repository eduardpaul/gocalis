# Roadmap

Ideas taken from Home Assistant's Voice Support app
([OHF-Voice/app-voice-support](https://github.com/OHF-Voice/app-voice-support)),
compared against the gocalis wake word path. What has already been built is in
[wake-word.md](wake-word.md): the recognizer's second opinion on the wake word,
a command said in one breath with it, and the VAD hearing the turn at the wake
word's level.

## Next

### Several spellings per wake word in `keywords.txt`

The spotter (`sherpa-onnx-kws-zipformer-gigaspeech-3.3M`) is an English model.
A Spanish speaker's "Hey Alfred" is not the English one, and the measurements in
[wake-word.md](wake-word.md) show the spotter is the weakest stage: it misses a
large share of wake words that the recognizer then hears clearly (it caught
24% of synthesized Spanish "Hey Alfred"s), and lowering its threshold from
0.25 to 0.10 only took that to 25%.

Home Assistant's largest single gain came from the same kind of fix: accepting
three pronunciations of "nabu" took British speakers from 65.5% to 92.5%.

In sherpa-onnx, one keyword can have several token spellings, each with its own
boost and threshold, under one label:

```
▁HE Y ▁A L F RE D :2.0 #0.20 @HEY_ALFRED
▁A Y ▁A L F RE D :2.0 #0.20 @HEY_ALFRED
▁HE Y ▁A L F R E D :2.0 #0.20 @HEY_ALFRED
```

Generate candidate spellings from how Spanish speakers say the word, then pick
them with `tools/wakeeval` (its `-keyword` flag takes a keywords file line). Because the
second opinion now refuses what the spotter wrongly fires on, the spotter can
be made more eager than before.

### Recordings of the household as the test set

`tools/wakeeval` measures on synthesized speech. The numbers that matter are on
the household's own voices, devices and rooms. Extend `internal/diagnostics`
to keep, when enabled, the 3 s around every detection (accepted or refused)
with its verdict and transcript, plus a short sample of what was said when
nobody complained. Label them, add them to the evaluation corpus, and pick
`kws.verify` thresholds, phrases and confusables from them. Every number in
Home Assistant's `wake.yaml` comes with a measurement like this.

## Later

### Choose one node when several hear the wake word

When two nodes hear one person (two rooms with open doors, a doorbell and a
hall speaker), each starts its own turn. Home Assistant treats detections of
one wake word within 1 s of each other as one utterance and lets the node that
heard it best answer. "Best" is the wake word's level above the background:
the 90th percentile of its 20 ms frame levels minus the 10th, in dB. The others
are told it was answered elsewhere, most without being verified at all.

In gocalis this belongs in the brain, which already knows every node: hold a
detection for up to the verifier's own time, compare the clarity of the
others that arrive, and start the turn only on the clearest. The pre-roll the
verifier already keeps is the audio to measure. Not needed while
`living_room` and `front_door` cannot hear the same person.

## Not planned

- **Kaldi grammar decoding** (Home Assistant's main verifier). It needs C++
  binaries, OpenFST graphs built per wake word and an English acoustic model
  (~250 MB); nothing in Go links it. The recognizer gocalis already loads does
  the same job in the household's language.
- **Parakeet CTC scoring** (Home Assistant's second opinion on the verifier).
  It needs the model's per-frame log-probabilities, which sherpa-onnx's Go API
  does not return, and the model is English.
