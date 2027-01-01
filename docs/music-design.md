# Music, and who has the speaker

Status: proposal, 2027-01-01. Nothing here is built. The code described as "today" is `main` at 0a9acbb.

gocalis should play music the way a smart speaker does: it plays on while other things happen, gets out of the
way when somebody speaks, and comes back. That cannot be added as one more command, because today whatever
makes a sound owns the whole room until it ends. This document replaces that rule first and puts music on top.

- [What a person experiences](#what-a-person-experiences)
- [Why today's model does not fit](#why-todays-model-does-not-fit)
- [The new model](#the-new-model)
- [Rules: who gives way to whom](#rules-who-gives-way-to-whom)
- [Conversation](#conversation)
- [Speaker output](#speaker-output)
- [Music sessions](#music-sessions)
- [Commands, events and settings](#commands-events-and-settings)
- [How each current operation moves over](#how-each-current-operation-moves-over)
- [When things go wrong](#when-things-go-wrong)
- [Order of work](#order-of-work)
- [Risks and what is not known](#risks-and-what-is-not-known)
- [Alternatives turned down](#alternatives-turned-down)
- [Decisions to confirm](#decisions-to-confirm)

## What a person experiences

| While music plays | The music |
|---|---|
| The wake word is heard | gets quieter at once |
| It was not the wake word | returns to its volume |
| It was: a command, the thinking, the answer | pauses, and fades back in after the answer |
| An announcement | gets quieter and plays on |
| An alarm or timer | gets quieter until it is dismissed |
| A call | pauses; resumes if the call took less than 10 minutes, otherwise stays paused |
| "Stop" | stops what was on top when it was said: an alarm, else an announcement, else the music |
| "Quieter" | changes that room's volume; the voice never falls below a floor |
| Another station is asked for | is replaced |

Targets. They are goals to test against, not measurements:

| | Target |
|---|---|
| Wake word heard over the device's own music, at normal volume | 9 of 10 |
| Detection to quieter music | 0.3 s |
| False wakes in an evening of music | 1 at most |
| Dropouts heard in an hour | none |
| End of the answer to music back | 2 s |
| Calls, announcements, asks | as today |

Not in scope: finding music (what "play some jazz" means belongs to the automation or the assistant, which send
gocalis a URL), libraries and playlists, music on cameras, doorbells or phone rooms, and alarms themselves.
Alarms have their place in the rules so that they fit later.

## Why today's model does not fit

A node has one queue (`internal/brain/queue.go`) and one state (`internal/node`). Whoever holds the queue holds
the speaker, the microphone and the exchange with the person, all three, until it lets go.

| Today | What it costs |
|---|---|
| `IDLE` means both "nothing sounds" and "the wake word is on" (`nodeState` in `internal/runtime/runtime.go`) | a node that plays cannot be woken, unless an exception is made for each kind of sound |
| Two sounds never overlap outside a call | nothing can get quieter; it can only be cut |
| Five kinds of turn (`ordinary`, `exclusive`, `background`, `speech`, `overSpeech`) | each new behaviour adds a kind, and its exceptions to all the others |
| `Play` and `PlayStream` block, and each opens the speaker again | no continuous sound, a gap between two sounds, and no way to tell when a sample is heard |
| The answer to a command is an unrelated `tts` that comes later (`signs.go` guesses it with a 20 s timer) | nothing knows that an exchange is still going on, so music would return between the question and its answer |
| A call has a mixer of its own (`internal/intercom/mixer.go`), and a second path for everything said in it | a `tts` and an `ask` are each written twice, once for a call |

## The new model

One state becomes three, each with one owner.

```
   what a person says                       what a client asks for
          |                                          |
          v                                          v
  +----------------+   claims a layer   +------------------------+
  |  Conversation  | -----------------> |         Focus          |
  |  who is being  |                    |  one table of rules    |
  |  listened to   | <----------------- |  per node              |
  +----------------+   effects          +------------------------+
          ^                               ^          |
          |                               |          | gain, pause, stop
   microphone                    +----------------+  v
   (ears open or not)            | Music sessions | +-------------------+
                                 | of the house   | |  Speaker output   |
                                 +----------------+ |  one per node     |
                                                    +-------------------+
```

- **Speaker output:** plays several sounds at once, each on a track with its own volume. It decides nothing.
- **Focus:** per node, which *layers* are active and what each does to the others. It touches no audio.
- **Conversation:** one exchange with a person, from the wake word to the end of the answer.
- **Music session:** what plays in the house, where and how loud. It outlives the command that started it.

Two rules hold the design together:

1. No component looks at another's state to decide whether it may play. It asks focus, and follows what focus
   answers.
2. Whether the microphone is listened to does not depend on "idle". It depends on the conversation, and on
   whether the device can hear over its own sound.

## Rules: who gives way to whom

### Layers

| Layer | What is on it |
|---|---|
| `call` | an intercom call: `live`, or `waiting` with its ring-back tone |
| `conversation` | wake replies, chimes, prompts, answers; a requested `ask` |
| `alert` | alarms and timers (later) |
| `announcement` | a `tts` that answers nobody; a `play` |
| `media` | music |

### Effects

Each cell says what the active layer (row) does to the other (column).

| Active | `conversation` | `alert` | `announcement` | `media` |
|---|---|---|---|---|
| `call`, live | refused; with the in-call options, the node is set aside from the call | ducked | refused; with `call_mode`, mixed into the call | paused |
| `call`, waiting | plays, the tone pauses | plays, the tone pauses | plays, the tone pauses | paused |
| `conversation`, wake word not confirmed yet | | ducked | unchanged | ducked |
| `conversation`, confirmed | the next one waits | muted while listening, else ducked | the one under way: see below; new ones wait | paused |
| `alert` | plays, the alert ducks | the next one waits | plays, the alert ducks | ducked |
| `announcement` | see below | | the next one waits | ducked |

- **Ducked:** 20 dB quieter, in 100 ms; back in 500 ms.
- **Paused:** the sound stops and keeps its position. A live stream goes on from "now".
- **Muted:** the sound runs on unheard.
- **Waits:** in its layer's queue, by `priority`, then by arrival, as today. `priority` orders one layer only.
- **An announcement under way when a conversation starts:** the wake word cuts it where
  `kws.wake_while_speaking` is on; where it is off the wake word is not listened for, as today. A requested `ask`
  waits for it to end.

The table is data, in one Go file, with a test that goes through every cell. A new behaviour is a changed cell,
not a new kind of turn.

### The component

```go
package focus

type Layer int // Media, Announcement, Alert, Conversation, Call

// Phase narrows a layer: a call waits or is live, a conversation is
// unconfirmed, listening or otherwise active.
type Phase int

type Effect struct {
	Kind EffectKind // Full, Duck, Mute, Pause, End
	Why  error      // with End: brain.ErrPreempted, ErrStopped, ErrIntercomActive, ...
}

// rule is the table: what active does to other.
func rule(active Layer, phase Phase, other Layer) Effect

// Request waits for the node on the claim's layer, or fails at once when the
// rules refuse it.
func (f *Focus) Request(ctx context.Context, c Claim) (*Grant, error)

// A Grant is held for as long as the layer is in use.
func (g *Grant) Context() context.Context // ends with the cause, as a Turn's does
func (g *Grant) Effects() <-chan Effect   // what to do now; only the latest is kept
func (g *Grant) SetPhase(Phase)
func (g *Grant) Release()
```

When several layers are active, the strongest effect wins: End, Pause, Mute, Duck, Full. Focus holds one lock per
node and calls nothing while it holds it.

What stays true, each with a test:

- Each layer has at most one holder per node; on `media` it is a session.
- A live call ends a requested `ask` and an announcement with `ErrPreempted`, and refuses new ones with
  `ErrIntercomActive`. It pauses music; it does not end it.
- Nothing starts over a command while a person is being listened to.
- Every claim that waits ends: admitted, refused, cancelled, or with the node.

## Conversation

A conversation has an id and one state. It replaces the node's state, `signs.go`'s guesses, and the `wakePending`
and `continuing` flags of the runtime.

| State | Music | Light | Ends when |
|---|---|---|---|
| `detected`: wake word heard, not confirmed | ducked | listening | confirmed, refused, or another room answers |
| `listening` | paused | listening | the person pauses, or says nothing |
| `thinking`: speech becoming text | paused | thinking | there is a transcript |
| `awaiting`: the client works on the answer | paused | thinking | an answer, `conversation_end`, or 20 s |
| `replying` | paused | off | the answer has been heard |
| `closing` | paused | off | 1.5 s without a next question or answer |

### Answers belong to their question

The `wake` event carries a `conversation_id`. A `tts` or `ask` that names it is part of that conversation: it
plays at once, on the conversation layer. A `tts` without it is an announcement, and waits until the conversation
is over.

A command that gets no spoken answer ("turn off the light") is closed with `conversation_end`, so the music comes
back at once and not after 20 s.

An answer may come after the 20 s: it opens its conversation again. One sent to another node than the one that
was spoken to is an announcement there.

This is the one place where clients **must** change together with gocalis. An automation that does not send the id
would have its answer held for up to 20 s.

A requested `ask` is a conversation too. It ends with its result, and the 1.5 s of `closing` cover what the
requester says next.

### When the microphone is listened to

| | Device that hears over its own sound | Other devices |
|---|---|---|
| Wake word | no conversation is on (in a live call: only with `kws.wake_in_call`) | the same, and nothing of its own can be heard |
| Capture | the conversation listens, or barge-in is armed | the same, and nothing of its own can be heard |

"Can be heard" comes from the speaker output: from the first audible sample until the last one has left the device,
plus `auto_ask_capture_delay_seconds`. It replaces `SPEAKING` as the half-duplex gate.

A device hears over its own sound when it is declared to: `echo_cancellation`, or its transport's `echo_free`, as
today. Music needs that declaration: without it the device could not be woken while it plays, so a configuration with
`speaker.media` on such a node is refused.

`kws.wake_while_speaking` keeps deciding about speech. It can go once the same devices are measured with speech.

### Which room answers

`wakeflow.Rooms` stays. Two things change with music:

- **Levels.** The loudest room wins, and music in a room makes it louder. While music plays anywhere, a node
  compares the power of the wake word *minus* the power it heard in the 2 s before it. Without music the level is
  measured as today. Comparing with the background was turned down before because of microphones that suppress
  noise ([wake-word.md](wake-word.md#one-wake-word-one-room)), so this has to be measured and not assumed.
- **Ducking.** Every room that detects the wake word ducks its own music. The rooms that lose return to full.

## Speaker output

### The port

`AudioNode.Play` and `PlayStream` go. A node has one output for as long as it is registered:

```go
package audionode

type Track int // Voice, Media

type Output interface {
	// Play starts src on a track and returns at once.
	Play(t Track, src PCM16Source, o PlayOptions) Playback
	// SetGain changes a track's level over ramp.
	SetGain(t Track, db float64, ramp time.Duration)
	// Audible tells whether anything can be heard, and since or until when.
	Audible() (now bool, edge time.Time)
}

type PlayOptions struct {
	At time.Time // when the first sample is to be heard; zero: as soon as possible
}

type Playback interface {
	Pause()
	Resume()
	Stop() // with a short fade
	Heard() time.Duration // how much of it has come out of the speaker
	Done() <-chan struct{}
	Err() error
}
```

Two implementations:

- **`hostmix`** mixes in gocalis and hands 20 ms frames to a small per-transport sink. For the local sound card,
  cameras, doorbells, phone rooms and, at first, satellites.
- **The satellite's own**, which has both tracks on the device (below).

Three things get simpler at once: a prompt and its chime no longer have to be joined into one sound to avoid a
gap (`promptSource`), `meter` is replaced by `Heard`, and "what gocalis is saying" (`Brain.Saying`) starts and
ends with what is heard.

### Each device

| Device | Mixing | Rate | Connection | Music |
|---|---|---|---|---|
| Local sound card | gocalis | 48 kHz | open while something plays, and 5 s more | yes |
| Satellite | on the device | 16 kHz now | always | yes |
| `rtc_stream` | gocalis | as today | held by the grant, as a turn holds it today; no idle sound is sent | no |
| `remote_room`, `telegram_call` | gocalis | as today | as today | no |

**Local sound card.** Ducking is as fast as the buffer between the mixer and the speaker is short. Today `aplay`
takes its audio through a pipe with the system's default size, which can hold seconds. The sink asks `aplay` for an
80 ms buffer and shrinks the pipe to 4 KB (about 40 ms at 48 kHz mono), which adds up to some 150 ms. The card's
own clock paces the mixer, so there is no drift to handle. Volume is applied in the mixer, before the device, so
the device's echo canceller sees what is really played.

**Satellite.** Over Wi-Fi, music needs seconds of buffer, and ducking has to be immediate. Only a mixer on the
device gives both.

- *Gocalis to device:* binary frames get one leading byte for the track. Text messages keep the signs and gain
  `gain <track> <db> <ms>`, `pause media`, `resume media`, `flush <track>`.
- *Device to gocalis:* once a second, and at every change, how much of each track has been played and how much is
  buffered. gocalis paces the music by it.
- The music buffer is 10 s in the board's PSRAM: 320 KB at 16 kHz mono. gocalis never fills it, so the device
  always reads on and a spoken answer is not stuck behind music in the same connection.
- The voice track keeps today's 100 ms cushion.
- ESPHome has a [mixer speaker with ducking](https://esphome.io/components/speaker/mixer/). Whether to use it or a
  few lines in our component is decided when building: our component writes to the speaker itself today.

16 kHz is how this firmware is set up, and limits music to roughly the sound of a phone call in HD. 48 kHz needs
another firmware on the board's XMOS chip, and flashing it has
[left boards unusable](https://github.com/formatBCE/Respeaker-ESPHome-integration/issues/94). It is not needed for
anything else here and is a separate decision.

### Sync between rooms

`PlayOptions.At` and `Heard` exist for this. Each output knows its delay from hand-over to sound, plus a measured
offset in the configuration (`speaker.delay_ms`).

- **Messages:** a broadcast gets the grant of every room, waits up to 1 s for them, then gives all of them one
  start time. A room that is not ready by then starts when it can, as today. Clocks do not drift enough to matter
  in a few seconds.
- **Music:** over a song, two devices' clocks do drift apart, and something has to correct it all the time. That
  is what Snapcast and Sendspin do, and gocalis does not do it again. Their receiver becomes a source of the
  `media` track, under the same rules. Which one is decided at that point.

## Music sessions

```go
package media

type Session struct {
	ID       string
	Source   Source    // url, title
	Rooms    []string
	State    State     // starting, playing, paused, retrying, stopped, failed
	Position time.Duration
}
```

- A session asks focus for the `media` layer in each of its rooms and follows the effects.
- **One room:** Pause really pauses, and keeps the position.
- **Several rooms:** the room with the conversation is muted and the others are ducked, so that it comes back in
  step with them.
- A new session in a room ends that room's part of the old one. A session without rooms ends.
- Nothing starts again by itself after gocalis restarts: music at three in the morning after a power cut is worse
  than silence.

**Sources.** An `ffmpeg` process per session decodes a URL to 48 kHz mono PCM, into a buffer of a few seconds. It
covers internet radio, files and podcasts, and has to be added to the image. Commands come from outside, so:

- only `http` and `https`, and files below the folders in `media.dirs`; `ffmpeg` gets the same protocol list;
- the URL is an argument, never part of a shell line;
- a limit of 4 sessions, and the process ends with its session.

Spotify (through librespot) is later one more source with the same interface.

## Commands, events and settings

### New

| Command | |
|---|---|
| `media` `{"node_ids": ["living_room"], "url": "https://…", "title": "…"}` | plays; answers `media_started` or `error` |
| `media_pause`, `media_resume`, `media_stop` `{"node_id": "living_room"}` | the session in that room |
| `media_move` `{"node_id": "living_room", "node_ids": ["kitchen"]}` | the same session, elsewhere, from the same position |
| `conversation_end` `{"conversation_id": "…"}` | no answer is coming |

`media` is not a request that completes when the music ends. It completes when the music starts, and what happens
later is state.

### Changed

| | |
|---|---|
| `tts`, `ask` | take `conversation_id` |
| `wake` | carries `conversation_id`, and `over`: the layer that was on top when the wake word was said, paused music included; empty if there was none |
| `stop` | with a `conversation_id`, stops what `over` says. Without one (a button), stops the topmost of conversation, alert, announcement, media. `"layer"` names one, or `"all"`. `"queued"` as today. Never a call |
| `set` | takes `volume` (0 to 100) and `volume_by` (-100 to 100); kept in the `state_file` like `wake` |

`over` is what makes "stop" do the right thing: said over an announcement that plays over music, the announcement
has already been cut, and the music must go on.

"Stop", "pause" and "quieter" are recognised by the client with fixed rules. They must not wait for a language
model. gocalis keeps to sound, ears and order, and does not learn what words mean.

### State

`state_changed` goes. The retained `state/node/<id>` gets what it lacked, and the same object is in `/api/nodes`
and, at each change, in a `node_state` event:

```json
{
  "node_id": "living_room", "ready": true,
  "settings": {"wake": true, "volume": 40},
  "conversation": {"id": "c-81", "state": "listening"},
  "sounding": ["media"],
  "media": {"session_id": "m-12", "title": "Radio", "state": "paused"}
}
```

`state/media` holds the sessions of the house, as `state/intercom` holds the calls.

### Configuration

```yaml
media:
  enabled: true
  dirs: ["/music"]
nodes:
  - node_id: living_room
    speaker:
      media: true      # needs echo_cancellation
      volume: 50       # until somebody sets another one
      voice_floor: 40  # the voice is never quieter than this volume
      duck_db: 20
      delay_ms: 0      # measured, for sync
```

With no `speaker` block a node sounds as it does today.

## How each current operation moves over

| Today | New |
|---|---|
| `tts` (`speechTurn`) | `announcement`; with a `conversation_id`, `conversation` |
| `play` (`ordinaryTurn`) | `announcement` |
| `ask` (`ordinaryTurn`) | `conversation`, requested |
| Wake word turn | `conversation`, from the detection on |
| `AcquireNodeOverSpeech` (`overSpeechTurn`) | the cell "conversation confirmed, on an announcement" |
| `AcquireNodeIntercom` (`exclusiveTurn`) | `call`, live |
| `AcquireNodeBackground` (`backgroundTurn`) | `call`, waiting: the tone is the call's own sound |
| `Turn` | `Grant`; its context and causes stay as they are |
| `nodeQueue.expect`, `over` (a broadcast still being synthesized) | a claim that waits with its audio not ready |
| `Speaking()`, `StopSpeech()` | the `announcement` layer's holder |
| `callee`, on demand (`brain.take`) | inside `Request`: connecting and ringing belong to getting the grant |
| `IDLE`, `LISTENING`, `PROCESSING`, `CHALLENGING` | states of the conversation |
| `SPEAKING` | `sounding`, and `Audible` for the half-duplex gate |
| `INTERCOM`, `RINGING` | the `call` layer, and the call's own state |
| `signs.go` | a function from the conversation's state to the light |
| `CallLine.Play`, `Hold` | kept: how the in-call cells of the table are carried out |

Goes away: `internal/brain/queue.go`, `internal/node`'s states, `Speaking`, `StopSpeech`, `promptSource`, `meter`,
`AudioNode.Play` and `PlayStream`. Nothing of it is kept beside the new code.

Outside the service, these read the room states and change with it: the dashboard (`web/src/App.jsx`,
`components/NodeGrid.jsx`, `components/EventLog.jsx`) and the Node-RED node `gocalis-wake-trigger`, whose status
does not follow the node today: it waits for a `state_change` event with `new_state`, and gocalis sends
`state_changed` with `state`. The automation has to send `conversation_id`.

## When things go wrong

| What happens | What a person notices |
|---|---|
| The device drops off while music plays | the session waits 60 s for it, then ends with `media_failed` |
| The stream breaks | silence, then the music again; tries for 2 minutes, then `media_failed` |
| The client never answers a command | music returns after 20 s |
| The recognizer is slow or fails | ducked music returns with the refusal; as today, a failed check on a quiet node accepts |
| The wake word was not meant | the music dips for about half a second |
| The satellite's Wi-Fi stalls | up to 10 s are covered by its buffer |
| A call takes longer than 10 minutes | the music stays paused, and "resume" brings it back |
| gocalis restarts | the music is gone |

## Order of work

Each step goes live on its own and is used for a few days before the next. Steps 2 to 4 are the new base, and
change nothing a person notices.

1. **Test: wake word over music.** No code. Music from a second program on the local speaker, while its gocalis
   node is idle: the wake word 10 times at each of three volumes, then 30 minutes of songs for false wakes. gocalis's
   own sounds fail meanwhile, as the card is taken. The result sets `duck_db` and the volume music may have. If the
   device hears nothing at normal volume, steps 2 to 4 still stand, and step 5 is thought over.
2. **Speaker output.** `Output`, `hostmix` and the sinks. The queue and the states stay. Done when the tests pass
   and the delay from a `tts` to its first sound is no longer than now, on every kind of device.
3. **Focus.** The rules table replaces the queue and the kinds of turn.
4. **Conversation.** Ids, states, `node_state`; the dashboard, the Node-RED node and the automation move with it.
5. **Music on the local speaker.** Sessions, `ffmpeg`, `media`, volume, "stop". The node has to declare
   `echo_cancellation`, which also opens its microphone during its own speech: barge-in and calls are tried again
   with it.
6. **Music on the satellite.** Two tracks and the buffer in the firmware. Its wake word over music is tested first,
   as in step 1.
7. **Messages in sync,** with the offsets measured by recording two rooms with one microphone.
8. **Music in sync,** then **Spotify.**

### Tests

The tests of today describe behaviour that has to survive, and most name it without the queue. They move over with
their assertions unchanged, apart from the names of states:

- calls: `TestIntercomPreemptsTurn`, `TestIntercomRejectsSpeak`, `TestTheDoorSpeaksWhileTheCallWaits`,
  `TestIntercomHoldSetsNodeAside`;
- stop: all of `internal/brain/stop_test.go`;
- asks: `TestBargeInPreservesSpeechAndContinuesTurn`, `TestStopEndsAskAtAnyStage`, `internal/ask/callee_test.go`;
- wake word: `TestOneWakeWordOneRoom`, `TestTheWakeWordOverSpeechInTwoRooms`, `internal/runtime/wake_test.go`.

`queue_test.go` is rewritten against focus. New ones: every cell of the table; random sequences of claims, which
must leave nobody waiting and never two holders; the mixer against known samples (levels, ramps, no clipping); and
a simulated room in which the microphone hears the music and a voice.

## Risks and what is not known

| | |
|---|---|
| **Hearing the wake word over music** | Not measured on either device. Both cancel their own echo, but that is built for voices. Step 1 tells for the local speaker |
| **Music from the next room** | A device cancels only what it plays itself. Loud music next door stays in its microphone: it hurts both the wake word and the choice of room |
| **The base touches calls, asks and every device** | The largest risk of a regression. Hence three steps that go live one by one, and the kept tests |
| **Sung words** | May wake a device or be taken for the command. Pausing for the conversation covers the second; step 1 counts the first |
| **Delay of `aplay` with small buffers** | 150 ms is arithmetic, not a measurement, and the Pi does other work. If it stutters, the buffer grows and ducking slows |
| **First sound on cameras and doorbells** | Keeping the output separate from the turn must not keep a camera's talkback open, or open it later |
| **The satellite's memory and CPU** with two tracks | Not tried |
| **Volume of music against the voice** | Stations differ in loudness. May need levelling in `ffmpeg` |

## Alternatives turned down

- **Music as a background turn that pauses for everything.** About the smallest change, since the ring-back tone
  works that way. Music would stop dead for every announcement, could not get quieter, and would add one more
  exception to each kind of turn. It is also not on the way here: its code would be thrown away.
- **A separate player beside gocalis, mixed by ALSA (`dmix`).** Two programs on one card, and gocalis would have to
  control the other's volume from outside. It does not exist for the satellite.
- **Ducking only, never pausing.** What is left of a singer's voice after echo cancellation can count as speech and
  keep the turn open, as a television did.
- **Snapcast or Sendspin as the base of everything.** They solve sync, which comes last, and know nothing of wake
  words, calls and answers. They fit below this design as sources.

## Decisions to confirm

The document assumes the first option of each.

1. **During a conversation the music pauses** (or: only gets quieter).
2. **After a call the music returns if the call was shorter than 10 minutes** (or: always, or never).
3. **One volume per room, with a floor for the voice** (or: separate volumes for music and voice).
4. **Internet radio and files first** (or: Spotify first, which adds another program and an account).
5. **The automation changes together with step 4** to send `conversation_id`.
