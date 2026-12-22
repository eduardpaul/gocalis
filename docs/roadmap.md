# Roadmap

Three threads: [the wake word](#the-wake-word),
[runtime control](#runtime-control) and
[a voice that fits a narrowband speaker](#a-voice-that-fits-a-narrowband-speaker).
Measurements taken at one installation, which some of this was decided on, are
in [field-notes.md](field-notes.md).

## The wake word

Ideas taken from Home Assistant's Voice Support app
([OHF-Voice/app-voice-support](https://github.com/OHF-Voice/app-voice-support)),
compared against the gocalis wake word path. What has already been built is in
[wake-word.md](wake-word.md): the recognizer's second opinion on the wake word,
a command said in one breath with it, and the VAD hearing the turn at the wake
word's level.

### Next

#### Several spellings per wake word in `keywords.txt`

**Done:** [`keywords.txt`](../keywords.txt) holds the five spellings below that
fired (L0, L1, L2, L3 and "alfred" alone), and both nodes use it: 44.9% of
wake words caught. Still to do: confirm on the household's recordings.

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

`wakeeval probe` runs the spotter alone over the corpus with a keywords file
of spellings, each labelled so it reports which one fired. First results
(threshold 0.25, 3100 streams, synthesized voices):

| spotter | wake words caught | near misses fired | other speech fired |
|---|---|---|---|
| `▁HE Y ▁A L F RE D` alone (today) | 21.9% | 0% | 0% |
| + `▁HE ▁A L F RE D`, `▁A ▁A L F RE D` and 6 more | 32.9% | 0% | 0% |
| + `▁A L F RE D` ("alfred" alone) | 44.9% | 1.8% | 0% |
| the same, with an automatic gain in front (`-agc`) | 56.5% | 2.4% | 0% |

The near misses "alfred" alone fires on ("Mira al frente", "El alférez") are
ones the recognizer's check refuses, except "Al freír el huevo". A boost of
`:2.0` on every line added nothing. The gain helped quiet and faint speakers
(faint 29% -> 79%) and cost a little in noise (39% -> 37%); it belongs where a
node's audio has no AGC of its own. The spellings were picked on the same
synthesized voices they were measured on: confirm them on the household's
recordings before relying on the numbers.

#### Or: the recognizer as the spotter

`wakeeval probe -asr-spotter` drops the English spotter: every time the VAD
hears speech, Moonshine transcribes its first 2.5 s and `wakematch` looks for
the wake phrase. On a fifth of the corpus it caught 55.3% of wake words
against the spotter's 21.2% on the same streams (noisy 62% vs 12%, far 26% vs
0%), with no false fires on 450 negatives. The costs: the recognizer runs on
all speech in the room, not only after a detection (about 0.6 s of 4 threads
per utterance, so a television keeps it busy), and the answer comes when the
utterance pauses or 2.5 s into it, plus the recognizer's time, instead of as
the wake word ends. A hybrid keeps the spotter, with its spellings, for the
fast path and runs the recognizer on utterances the spotter did not fire on,
within a CPU budget per node.

Done as that hybrid, per node: `kws.asr_fallback` (see wake-word.md). The CPU
budget is one utterance at a time.

#### Tried: a Spanish keyword spotter

[`jguerrisi/sherpa-onnx-kws-zipformer-es-3M-2026-08-08`](https://huggingface.co/jguerrisi/sherpa-onnx-kws-zipformer-es-3M-2026-08-08)
is the same recipe as the English spotter (icefall Zipformer transducer,
3.3M parameters) trained on 300 h of Spanish audiobooks (Multilingual
LibriSpeech, CC BY 4.0), by one author, for distress phrases ("ayuda",
"policía"). It loads unchanged in gocalis. Measured with `wakeeval probe`
(threshold 0.15):

| room | English, today | English, best spellings | Spanish, `▁al f re d` |
|---|---|---|---|
| clean | 44.7% | 81.8% | 85.9% |
| noisy | 15.3% | 38.8% | 3.5% |
| far | 0.6% | 1.8% | 1.8% |
| quiet | 35.9% | 73.5% | 72.4% |
| faint | 12.9% | 28.8% | 42.9% |
| all | 21.9% | 44.9% (1.8% of near misses) | 41.3% (no near misses) |

It never heard "hey alfred" as a phrase in any spelling ("ey", "hei", "oye"
…), only "alfred"; it falls apart in noise, needs 2.5 times the English
spotter's CPU, and its card's evidence is one 9-minute clip. Not adopted. As
a second spotter beside the English one it might add the quiet and faint
rooms; that union is not measured.

#### Next: a wake word model of our own

**Started:** the training kit is in [`tools/wakeword`](../tools/wakeword/README.md); the choice of engine, how it
fits in gocalis and the first measurement in [openwakeword.md](openwakeword.md). What was thought before:


openWakeWord and microWakeWord train a small model for one wake word from
synthesized speech, and community tools train them in Spanish. It would need
its own inference in Go (openWakeWord is three ONNX models: mel spectrogram,
speech embedding, classifier), training data from voices other than the
Supertonic ones `wakeeval` measures with, and real recordings to check it.
The most work of the three, and the only one that is a model of this wake word.

#### Done: a wake word the spotter hears better ("Ambrosio")

In use: `keywords.txt` and `config.yaml`. "Hey Alfred"'s spellings are kept in
`docs/wake-names/keywords-alfred.txt` to switch back.

Measured with `tools/wakeeval` (synthetic voices, threshold 0.25), against
the 5 spellings of "Hey Alfred" in use now:

| wake word | spotter caught | spotter + check | near misses through the check |
|---|---|---|---|
| Hey Alfred | 44.9% | 40.2% | 0.2% |
| Hey Ambrosio | 77.4% | 74.9% | 0.2% |
| Ambrosio (alone) | 75.2% | 75.1% | 0.2% |

On voices left out while the spellings were chosen, the spotter caught 77.9%
against Alfred's 45.9%. Teodoro, Bernardo, Godofredo, Bautista, Leopoldo and
Policarpo did no better than Alfred. The spellings came from decoding what the
English spotter hears ("A M B RO SE"); it needs 18 of them, plus, under
`kws.verify`, the phrase "ella en procio" (how the recognizer writes "Hey
Ambrosio") and the confusable "ambrosía". Untried on real voices: check it
on household recordings (below).

#### Recordings of the household as the test set

`tools/wakeeval` measures on synthesized speech. The numbers that matter are on
the household's own voices, devices and rooms. Extend `internal/diagnostics`
to keep, when enabled, the 3 s around every detection (accepted or refused)
with its verdict and transcript, plus a short sample of what was said when
nobody complained. Label them, add them to the evaluation corpus, and pick
`kws.verify` thresholds, phrases and confusables from them. Every number in
Home Assistant's `wake.yaml` comes with a measurement like this.

### Later

#### Choose one node when several hear the wake word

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

### Not planned

- **Kaldi grammar decoding** (Home Assistant's main verifier). It needs C++
  binaries, OpenFST graphs built per wake word and an English acoustic model
  (~250 MB); nothing in Go links it. The recognizer gocalis already loads does
  the same job in the household's language.
- **Parakeet CTC scoring** (Home Assistant's second opinion on the verifier).
  It needs the model's per-frame log-probabilities, which sherpa-onnx's Go API
  does not return, and the model is English.

## Runtime control

gocalis takes actions (`tts`, `play`, `ask`, `asr`, `speaker_id`, `intercom*`,
`plugin`) with options per call, and one command that changes its own settings
while it runs: `set`.

### Done: `set`, settings kept by node

`{"action": "set", "node_id": "...", "settings": {...}}` on every transport
(`gocalis/cmd/set` over MQTT). How it is built, so the next setting is a small
change:

- **One command, a whitelist of settings** (`brain.NodeSettings`). A key that
  is not a setting is refused. Today: `wake`.
- **Kept by node id, not by the node being up** (`brain/settings.go`). A `set`
  sent before the node registers is taken and applied when it does; a node
  that goes and comes back (a plugin's) keeps it; with `state_file` it is kept
  across restarts. The automation that owns quiet hours sends the command
  when the hours change, not every time gocalis or a node restarts.
- **Control commands run in order.** `set` is marked `control` in the command
  table (`protocol.actions`): `Submit` runs it before it returns.
- **Node events.** `node_ready` and `node_gone` for every node, and
  `settings_changed` as the answer to `set`, all with the node's settings.
- **Retained state by declaration.** An event names the retained state it
  changed (`Response.StateKey`); the MQTT client publishes
  `state/<key>` from `Executor.State` and knows no event names.
  `state/node/<id>` holds `{node_id, ready, settings}`.

### Next: settings read per turn or per chunk

Each of these is read on every turn or every audio chunk, so it needs a field
in `brain.NodeSettings`, its validation (the same ranges as `config.go`) and
the read at the place below:

| setting | read where | what it is for |
|---|---|---|
| speaker volume, `rtc_stream.output_gain_db` | every playback (`brain.go`) | quieter at night, louder over noise |
| speaker volume, local nodes | nothing yet: `aplay` plays at full level. Reuse `audio.ApplyGainPCM16` or call `amixer` | the same for a local speaker |
| mic gain, `audio.gain` | every chunk (`localaudio.go`) | a noisy room without a restart |
| `kws.wake_responses` | every wake (`wake.go`) | a different reply to the wake word, or none |
| `kws.one_breath`, `auto_ask_timeout_seconds`, `post_speech_silence_seconds`, `auto_ask_record` | every wake, from a copy taken when the node starts | tuning without restarts, recording a turn on demand |
| `kws.wake_in_call` | every detection | the wake word during an intercom call only when wanted |
| `kws.verify.enabled` | every detection; off means skipping the check | stop the check if it starts refusing real wake words |
| `tts.sid`, `tts.speed` | passed to the engine on every synthesis (`speech.go`) | a slower voice at the door, a voice per room. The TTS cache is keyed by text, so its key must then include voice and speed |
| reload speakers | already on HTTP | a `reload_speakers` command after enrolling someone |

Volume first: it is the one automations ask for most.

### Later: possible, more work

- **The wake word's sensitivity and keywords** (`kws.threshold`,
  `keywords_file`) are fixed when the detector's stream is created.
  sherpa-onnx can open a stream with its own keywords, so recreating a node's
  stream would allow changing the wake word or its sensitivity at runtime. The
  swap has to happen without dropping audio from the node.
- **Diagnostics recording per node**: the recorder is created at node start.

### Not planned: config only, restart

The ASR, TTS, VAD and KWS models and their threads; adding or removing nodes,
stream URLs and audio devices; MQTT, security and ICE. These belong in
`config.yaml`.

## A voice that fits a narrowband speaker

A node whose speaker is a camera's takes G.711 at 8 kHz
(`talkback_codec: pcma`): a telephone band, nothing above about 3.5 kHz. That
limit stays, but within it the voice can be much louder and clearer than what
the TTS produces for a wideband speaker: most of a TTS voice's energy is below
250 Hz, which a small speaker cannot play and which only takes up headroom.

What to build: a per-node output profile, applied in Go before the encoder to
everything the node plays (replies, chimes, `play`): a high-pass, a presence
boost, a compressor and a limiter, with a preset for narrowband speakers and
the amounts settable. Not a property of one camera model: any small or
band-limited speaker gains from it. The chain tried, and what it measured, is
in [field-notes.md](field-notes.md); the amounts still have to be settled by
ear.

Done already for such devices: `rtc_stream.talkback_idle_seconds` opens the
backchannel only to play, for a speaker that makes a noise while its
backchannel is open.
