# The wake word: second opinion, one breath, VAD gain, the recognizer as a spotter

Four changes to what happens between a node's wake word firing and its turn
starting, after Home Assistant's Voice Support app
([OHF-Voice/app-voice-support](https://github.com/OHF-Voice/app-voice-support)).
All four are per node, under `kws:`, and off unless configured. The fourth,
`asr_fallback`, has its own section below.

```yaml
kws:
  auto_ask: true
  verify:
    enabled: true
    phrases:
      AMBROSIO: ["hey ambrosio", "ambrosio", "ella en procio"]   # keyword (its @label) -> how the ASR writes it
    confusables: ["ambrosía"]
    # min_similarity: 0.75
    # pre_roll_seconds: 1.5
    # post_roll_seconds: 0.4
    # timeout_seconds: 3
    # reject_empty: false
  one_breath: true
  vad_gain: false   # no measured effect; see "VAD gain" below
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

- the ASR wrote nothing (`empty`), only with `reject_empty: true`,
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
[Node:living_room] Wake check: no_match ("alfred" 0.38, rival "" 0.00, 612ms)
[Node:living_room] Wake check heard "pon la alfombra"        (log_level: debug only)
```

Home Assistant's lesson on phrases applies here: list every way the wake word
is written for your voices under `phrases`, and leave out of `confusables`
anything one of them may be written as. In Home Assistant, accepting three
pronunciations of "nabu" took British speakers from 65.5% to 92.5% recall.

### One wake word, one room

Two rooms with the door open, or a doorbell and the hall, hear the same person. A
speakerphone in another room than the speaker heard "Ambrosio" well enough to pass
the check (2027-01-01), and both it and the device the speaker was talking to
carried out the command, the far one as it misheard it.
Every detection is entered in one place (`wakeflow.Rooms`, in the brain), and of
those within 1.5 s of each other one node answers:

1. A detection waits 0.3 s for the other rooms'. With `verify` that is no delay:
   the check hears 0.4 s after the detection anyway. Nor is there one when no
   other node has its wake word on.
2. The node that heard the wake word loudest goes first. Only it is checked, so
   the recognizer is not kept busy with the same words from every room.
3. If the check refuses it, the next loudest goes. If not, it answers, and the
   others drop their turn without a chime or an event.

It answers as late as it can without a wait of its own: with `one_breath` 1.0 s
after the detection, otherwise once it is checked. With `wake_while_speaking` it is
before the node's speech is cut, also once it is checked. A louder room's detection
that comes until then, from a device that lags (0.3 s was measured between two
rooms, and Wi-Fi may stall), still goes first. One that comes later is too late,
however loud: a camera whose audio lags by more loses to a room farther away. So does what
`asr_fallback` finds in an utterance that was being said when another node
answered, or that began less than 1.5 s later.

In an intercom call a node that hears its own speaker has the other rooms' voices
on it. When one of those rooms claims the wake word too, it goes before that node
whatever the levels. Compared with a room outside the call, the node counts for
what it heard.

Loudness is the level of the loudest tenth of the last 1.2 s, not the distance to
the background (what Home Assistant compares). In a simulation of two rooms 12 dB
apart, microphones of different gain included, the loudest was the nearer one in
about 90% of the cases, whatever the microphones did to the noise. The distance to
the background did better without noise suppression (96%) and failed with it: a
far microphone that suppresses noise won 98% of the time. In a house, two devices
were measured about 25 dB apart when one was in another room, and about 6 dB when
the speaker was next to each: gains that differ by more than that (a camera's faint
microphone) could pick the wrong one. Every detection logs its level, which tells whether one microphone is so
much more sensitive than the others that it always wins:

```
[Node:living_room] Wake word heard at -31 dBFS
[Node:kitchen] Wake word heard at -44 dBFS
[Node:kitchen] Wake word answered by 'living_room'
```

A node that is speaking does not listen for its wake word, so a person who talks
to it then may be answered by the next room. With `wake_while_speaking` it does.

### gocalis's own voice

A node's echo cancellation takes out what that node plays, not what the next room
does. A reply with the name in it ("Soy Ambrosio") is a wake word to every other
microphone that hears it, said by a clear voice, and passes the check. So the brain
keeps what is being said, in every room, and a detection during it or up to 1.5 s
after is refused (`own_voice`) when the text holds the wake phrase, by the same
comparison, `verify.phrases` and `verify.confusables` the check uses: "la ambrosía"
in a reply does not count, since the check refuses it. It counts for the whole text, not
only for the moment of the name: a long reply that holds it cannot be interrupted
by voice, and a wake word said meanwhile in any room has to be repeated.

What does not hold the phrase needs nothing more: the recognizer hears something
else and the check refuses it. A node without `verify` has only its spotter, so
there a confusable does count.

### While the node speaks (`kws.wake_while_speaking`)

Off by default. The spotter (and `asr_fallback`) stays on during a `tts`. Of what
happens on a detection this is different:

1. The speech goes on while the rooms are compared and the recognizer checks.
2. It is cut only if the recognizer wrote the wake phrase. `fail_open` and
   `empty` do not count here: they refuse (`unverified`, `empty`).
3. The node is taken for the turn in the same step, so that no `tts` that waits for
   it is said over the command, whatever its `priority`.

Rooms that hear each other were tested with two simulated ones, each with the
other's speaker in its microphone and a spotter that fires on any voice: one
speaking or both, a broadcast, replies with and without the name, a check that
fails. One room at most is cut, and the answer to the command, which said the name,
woke neither. What real microphones, and their echo cancellation at full volume,
make of it has not been measured.

### One breath (`kws.one_breath`)

Without it, a wake word starts a turn that plays the reply (or the chime),
waits `auto_ask_capture_delay_seconds` and then listens, so "Hey Alfred, enciende la
luz" said without a pause is lost: the command is over before listening
starts.

With it, the node keeps capturing from the detection on. If the VAD hears at
least 0.1 s of speech between 0.3 s and 1.0 s after the detection (the wake
word's own tail is over by 0.3 s), the turn skips the reply, the chime and the
capture delay and listens on until the speaker pauses. Speech more than 20 dB
quieter than the wake word does not count, as Silero lets go of a loud word
slowly: on a living room recording it went on calling speech 0.75 s of silence
after "Ambrosio", which was then taken for a command. It does count when it is
still going on at 1.0 s, or when the second opinion read words after the wake
phrase: then it is a quiet command. The ASR transcribes the
pre-roll and the capture together, and the command is the text after the wake
phrase: after its first good enough match, so "Alfred, llama a Alfredo" keeps
"llama a Alfredo". Speech that starts later than 1.0 s counts as someone who
waited for the reply, even when the check made the decision late. If nothing
is left after the wake phrase (a cough after "Hey Alfred"), the node replies
and listens as if they had paused; the stop chime waits for the transcript, so
none is heard before the start chime then. Home Assistant measured why the cut should not simply be the
detection: the spotter fires as the pause after the wake word ends, so a
command said straight after it lost its first word 16% of the time. Here the
ASR hears the whole utterance and the cut is made in the text.

Otherwise (silence after the wake word) the turn runs as before. Needs
`auto_ask`. A wake word said during an intercom call (`wake_in_call`) works
the same way: the node's audio goes to the call and to the capture until the
check is done, and a command said in the same breath is listened to with the
node set aside from the call. The wake phrase is cut from the command by `verify.phrases` and
`verify.min_similarity` even when `verify.enabled` is false.

### VAD gain (`kws.vad_gain`)

For the turn a wake word starts, the VAD hears the node's audio raised so the
loudest 32 ms of the wake word (in the last 1.2 s of the pre-roll) is at
-30 dBFS: at least x1, at most x16. Silero misses speech far below full
scale, and a device without automatic gain control delivers a speaker across
the room there. Only the VAD's copy is raised: the ASR hears the audio as it
came. The gain is dropped when the turn ends, applies only while the turn
listens (not to the reply, the chime or the capture delay, when the node
hears itself), and is held down so the room's background (the quietest 10% of
the pre-roll) stays below -55 dBFS: a quiet wake word next to a television
does not raise the television to speech.

Off in `config.yaml`: it made no measurable difference on the synthesized
corpus (see Measurements).

### Quieter speech (`kws.ignore_quieter_db`)

A television's voices are speech to the VAD, so a turn listened for as long as
they talked. With this set, a chunk counts as speech only when its level (over
128 ms) is within that many dB of the loudest 128 ms of the wake word. Measured
on 2026-12-27 on a ReSpeaker Lite with a television on: it was 6 to 25 dB below
the speaker, and with 8 to 14 dB three turns that had stayed open for 2 to 10 s
ended 0.6 to 0.8 s after the last word; at 16 dB one of them did not.

It is for the turns a wake word starts. An `ask` sent to the node has no wake
word to take the level from. An ask that takes the node while a detection is
being checked is judged by that wake word's level.

Home Assistant's other two endpointing rules are already in gocalis: sherpa's
Silero wrapper starts speech at a probability of 0.5 and ends it below 0.35
(hysteresis), and needs 0.25 s of speech to start, so a cough does not restart
the silence count.

### The recognizer as a second spotter (`kws.asr_fallback`)

```yaml
kws:
  verify: {enabled: true, phrases: {AMBROSIO: ["hey ambrosio", "ambrosio"]}}
  asr_fallback:
    enabled: true
    # max_seconds: 6            # longest utterance transcribed
    # end_silence_seconds: 0.7  # silence that ends an utterance
    # pre_roll_seconds: 0.6     # audio kept before the speech onset
    # min_speech_seconds: 0.3   # less speech than this is not transcribed
```

For audio the keyword spotter hears badly. The spotter is an English model on
16 kHz audio; on a narrowband microphone (a camera's 8 kHz G.711) it misses
most wake words, gain does not help and its threshold changes nothing, while
the recognizer, in the language spoken, still writes them (the numbers from
one such camera are in [field-notes.md](field-notes.md)).

So, while the node is idle and its wake word is on, the VAD's verdicts cut its
audio into utterances (`pre_roll_seconds` before the onset, ended by
`end_silence_seconds` of silence or cut at `max_seconds`, dropped under
`min_speech_seconds` of speech), and each one the spotter did not fire on is
transcribed and judged as the second opinion judges (phrases, confusables,
`min_similarity`); an empty text is no match. A wake phrase starts the turn
the spotter would have started, without a second check:

- with a command after it in the same utterance ("Ambrosio, qué hora es") the
  stop chime plays, as after one breath, and the wake event carries the
  command: no reply, no listening. The utterance goes through the rest of the
  turn like speech the turn captured itself (the recording, the result).
  Without `auto_ask` the `wake` event still carries the command in `text`,
  since nothing will listen for it again;
- with the wake phrase alone, the turn replies and listens as usual.

The `wake` event's `detector` is `recognizer` for these turns and `spotter`
for the others, so a deployment can count which one is doing the work.

One utterance is transcribed at a time; one arriving while the recognizer is
busy is dropped (logged). Switching the wake word off (`set`, `wake: false`)
stops the transcriptions too.

**What it hears.** This option runs the recognizer on everything said near the
node, by anybody. gocalis keeps none of it: an utterance without a wake phrase
is dropped, and its text is not logged (at `log_level: debug` its length, word
count and best similarity are; the text of a match is logged at debug only).
Enable it where that is acceptable, and prefer the spotter where it works.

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
go run ./tools/wakeeval probe -corpus ./wakeeval-corpus -keywords spellings.txt -thresholds 0.25,0.15 [-agc] [-asr-spotter]
go run ./tools/wakeeval asr -corpus ./wakeeval-corpus -phrases "hey alfred,alfred"
```

`gen -wake "Hey Ambrosio" -near-misses near.txt -kinds wake,wake_cmd,near_miss`
builds a corpus for another wake word (its own near misses, one a line), and
`asr` reports how often the recognizer writes each wake clip as the wake phrase.
`run -livekit <model.onnx> -keyword @AMBROSIO -phrases "ambrosio" -thresholds 0.5`
measures the same flow with a [LiveKit model](wake-word-engine.md) in place of the spotter.

`probe` runs the spotter alone, fast, to compare keywords file spellings
(one a line, the first being the baseline), thresholds, an automatic gain in
front of the spotter, and the recognizer used as the spotter instead
([roadmap](roadmap.md)).

`gen` speaks every phrase of `tools/wakeeval/corpus.go` in each of the 10
Supertonic voices. `run` places them in four rooms, from a close talker in a
quiet room to a quiet, reverberant one, and compares the old flow with the new.
`-rejudge` judges the stored transcripts again with other `kws.verify`
settings, without running the ASR again.

`internal/runtime/wake_integration_test.go` runs a whole node (real models,
a stub transport, audio in real time) when `GOCALIS_WAKE_MODELS` and
`GOCALIS_WAKE_CORPUS` are set. `TestWakeLivekit` does it with the model in
`GOCALIS_WAKE_LIVEKIT`, and needs a corpus made with `-wake Ambrosio`.

## Measurements

The wake word is now "Ambrosio" (or "Hey Ambrosio"): see the
[roadmap](roadmap.md) for why. The measurements below were made with "Hey
Alfred"; the flow they measure is the same.

`tools/wakeeval` on 10 Supertonic Spanish voices saying "Hey Alfred" alone, "Hey
Alfred, <one of 15 commands>" without a pause, 25 near misses ("Hey, Alfonso",
"Al freír el huevo", "La alfalfa"…) and 20 everyday sentences, in five rooms:
clean (-20 dBFS), noisy (-26 dBFS, pink noise at 10 dB SNR), far (-38 dBFS,
reverb, 15 dB SNR), quiet (-46 dBFS) and faint (-58 dBFS). Spotter threshold
0.25, `phrases: ["hey alfred", "alfred"]`, no confusables, defaults otherwise.
The voices are synthetic; read the numbers as relative, not as what the
household will see.

### Second opinion

| | wake words caught | near misses fired | other speech fired |
|---|---|---|---|
| spotter alone | 24.1% (164/680) | 0/1250 | 0/1000 |
| spotter + check | 22.6% (154/680) | 0/1250 | 0/1000 |

- The spotter is the weak stage: it hears 45% of the wake words in the clean
  room, 15% in noise, 36% in the quiet room and almost none in the far one. At
  threshold 0.10 it hears 24.9%. It never fired on anything else, so at this
  threshold there was no false wake for the check to remove.
- The check kept 94% of what the spotter caught (154/164). All 10 refusals
  were `no_match`, mostly Moonshine writing "Hey Alfred" as "Ella al frente".
  Adding that as a phrase recovers them (23.7%) but then accepts 7% of near
  misses, so it is not in the defaults. Refusing empty transcripts
  (`reject_empty: true`) would drop recall to 20.0%: 11% of real wake words
  come back empty, against 0.3% of other speech.
- What the check would let through from a more eager spotter, measured by
  running it at the end of every near miss and sentence: 0.9% of near misses
  (11/1249) and 0.1% of other speech (1/995). The near misses it accepts are
  really heard as the wake word ("Al freír el huevo" -> "Alfred y el huevo")
  or come back empty; a `confusables` entry cannot fix the first kind.

### One breath

146 "Hey Alfred, <command>" streams the spotter caught:

| | command exactly right | first word right | word error rate |
|---|---|---|---|
| old flow (reply, chime, then listen) | 0% | 0% | 1.00 |
| capture cut at the detection | 0% | 1.4% | 0.63 |
| one breath (pre-roll + capture, wake phrase stripped) | 82.2% | 91.1% | 0.07 |

93.8% of them were taken as one breath. Of 18 "Hey Alfred" said alone, none
were (no reply wrongly skipped). Cutting at the detection loses the command's
first word nearly every time ("enciende la luz" -> "de la luz"), which is why
the cut is made in the text.

### VAD gain

No measurable effect. On 18 commands said after the reply, the VAD heard all
of them with and without gain, including the quiet room at a median of x3.5;
it found speech in 68% of frames either way. It is cheap and stays as a
safeguard for devices quieter than these rooms, but there is no number to show
for it yet.

### A fix found on the way

`internal/runtime/wake_integration_test.go` found that a command said after
the reply lost a soft first syllable ("apaga" -> "paga"), in the old flow as
in the new. A turn kept only 0.25 s of audio before the VAD first called it
speech, and Silero needs 0.25 s of speech, plus its window, before it does.
The capture now keeps 0.5 s.

### Time

The check took a median of 729 ms (p90 898 ms) on 4 threads with nothing else
running, and 1.97 s on 1 thread with four checks sharing the CPU. Set
`timeout_seconds` above what the node's machine needs; a check that times out
accepts.
