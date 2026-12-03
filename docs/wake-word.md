# The wake word: second opinion, one breath, VAD gain

Three changes to what happens between a node's wake word firing and its turn
starting, after Home Assistant's Voice Support app
([OHF-Voice/app-voice-support](https://github.com/OHF-Voice/app-voice-support)).
All three are per node, under `kws:`, and off unless configured.

```yaml
kws:
  auto_ask: true
  verify:
    enabled: true
    phrases:
      HEY_ALFRED: ["hey alfred", "alfred"]   # keyword (its @label) -> how the ASR writes it
    # confusables: ["al frente", "alfombra"]
    # min_similarity: 0.75
    # pre_roll_seconds: 1.5
    # post_roll_seconds: 0.4
    # timeout_seconds: 3
    # accept_empty: false
  one_breath: true
  vad_gain: true
```

## What happens on a detection

```
spotter fires ─┬─ pre-roll: the last 1.5 s the spotter heard (the wake word)
               └─ follow:   a capture of everything from the detection on
                    │
   0.4 s later ─────┤ verify: ASR(pre-roll + 0.4 s) holds the wake phrase?
                    │          no  -> "wake_rejected" event, no turn
                    │
   1.0 s later ─────┤ one breath: speech 0.3–1.0 s after the detection?
                    │          yes -> the ask takes over the follow capture:
                    │                 no reply, no chime, no capture delay;
                    │                 ASR(pre-roll + capture), and the command
                    │                 is the text after the wake phrase
                    │          no  -> the follow capture is dropped and the
                    │                 usual reply -> chime -> listen turn runs
                    │
    the whole turn: the VAD hears the node raised to the wake word's level
```

### Second opinion (`kws.verify`)

The spotter (`sherpa-onnx-kws-zipformer-gigaspeech-3.3M`) is a 3.3 MB English
model, tuned to fire cheaply. Home Assistant checks every detection with a
bigger model before answering; gocalis already loads one, the ASR model, in the
household's language. It transcribes the pre-roll and the first 0.4 s after the
detection, and `internal/wakematch` looks for the wake phrase in the text.

Words are compared by sound, not spelling. A Spanish ASR writes an English
or invented wake word several ways ("Hey Alfred", "Ey, Alfred", "Alfredo",
often without the unstressed "hey"), so each
word is folded to a Spanish phonetic key (b/v, c/k/q/z/s, ll/y, silent h, g/j
before e and i, doubled letters), and the phrase is matched against the best
run of up to one more word than it has, joined without spaces ("voca lis").
The similarity is one minus the edit distance over the longer length.

A detection is refused when:

- the ASR wrote nothing (`empty`; `accept_empty: true` accepts these instead),
- a `confusables` phrase matches the text `confusable_margin` (0.1) better
  than the wake phrase does (`confusable`), or
- the wake phrase matches less than `min_similarity` (0.75) (`no_match`).

Every failure accepts (`fail_open`): an ASR that errors or does not answer
within `timeout_seconds` leaves the detection as the spotter reported it. A
device that stops answering its name is worse than one that sometimes answers
the television. Only an ASR that ran and wrote something else refuses.

A refusal raises a `wake_rejected` event (`keyword`, `reason`, `text`: what the
ASR heard), and the node keeps listening for the wake word. Every check is
logged:

```
[Node:living_room] Wake check: no_match (heard "pon la alfombra", "alfred" 0.38, rival "" 0.00, 612ms)
```

Home Assistant's lesson on phrases applies here: list every way the wake word
is written for your voices under `phrases`, and leave out of `confusables`
anything one of them may be written as. In Home Assistant, accepting three
pronunciations of "nabu" took British speakers from 65.5% to 92.5% recall.

### One breath (`kws.one_breath`)

Without it, a wake word starts a turn that plays the reply (or the chime),
waits `auto_ask_capture_delay_seconds` and then listens, so "Hey Alfred, enciende la
luz" said without a pause is lost: the command is over before listening
starts.

With it, the node keeps capturing from the detection on. If the VAD hears at
least 0.1 s of speech between 0.3 s and 1.0 s after the detection (the wake
word's own tail is over by 0.3 s), the turn skips the reply, the chime and the
capture delay and listens on until the speaker pauses. The ASR transcribes the
pre-roll and the capture together, and the command is the text after the wake
phrase. Home Assistant measured why the cut should not simply be the
detection: the spotter fires as the pause after the wake word ends, so a
command said straight after it lost its first word 16% of the time. Here the
ASR hears the whole utterance and the cut is made in the text.

Otherwise (silence after the wake word) the turn runs as before. Needs
`auto_ask`. A wake word said during an intercom call (`wake_in_call`) always
takes the usual turn.

### VAD gain (`kws.vad_gain`)

For the turn a wake word starts, the VAD hears the node's audio raised so the
loudest 32 ms of the wake word (in the last 1.2 s of the pre-roll) is at
-30 dBFS: at least x1, at most x16. Silero misses speech far below full
scale, and a device without automatic gain control delivers a speaker across
the room there. Only the VAD's copy is raised: the ASR hears the audio as it
came. The gain is dropped when the turn ends.

Home Assistant's other two endpointing rules are already in gocalis: sherpa's
Silero wrapper starts speech at a probability of 0.5 and ends it below 0.35
(hysteresis), and needs 0.25 s of speech to start, so a cough does not restart
the silence count.

## What it costs

The check runs the ASR on ~1.9 s of audio, and the turn starts after it. On
4 threads of the x86 VM it was measured on, Moonshine base took about 0.25 s
a call plus 0.4 s per second of speech (`wakeeval bench`). With `one_breath`
the decision waits for 1.0 s of audio after the detection, partly overlapping
the check. Expect the reply or chime about 1 s after the wake word instead of
at once.

## Measuring it: `tools/wakeeval`

`tools/wakeeval` runs gocalis's own wake word code (`ai.WakeDetector`,
`ai.WakeVerifier`, `session.Session`, `internal/wakeflow`) chunk by chunk, in
audio time, over synthesized Spanish speech:

```sh
go run ./tools/wakeeval gen -tts ./models/sherpa-onnx-supertonic-3-tts-int8-2026-05-11 -out ./wakeeval-corpus
go run ./tools/wakeeval run -corpus ./wakeeval-corpus -out wakeeval-results.jsonl
go run ./tools/wakeeval run -rejudge wakeeval-results.jsonl -min-similarity 0.7 -confusables "alfombra,al frente"
go run ./tools/wakeeval bench -corpus ./wakeeval-corpus
```

`gen` speaks every phrase of `tools/wakeeval/corpus.go` in each of the 10
Supertonic voices. `run` places them in four rooms, from a close talker in a
quiet room to a quiet, reverberant one, and compares the old flow with the new.
`-rejudge` judges the stored transcripts again with other `kws.verify`
settings, without running the ASR again.

`internal/runtime/wake_integration_test.go` runs a whole node (real models,
a stub transport, audio in real time) when `GOCALIS_WAKE_MODELS` and
`GOCALIS_WAKE_CORPUS` are set.

## Measurements

(filled in below)
