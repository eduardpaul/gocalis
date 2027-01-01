# Music, and who has the speaker

Status: agreed on 2027-01-01; steps 2 to 4 are being built on `feature/audio-focus`. The code described as "today"
is `main` at 0a9acbb.

gocalis should play music the way a smart speaker does: it plays on while other things happen, gets out of the
way when somebody speaks, and comes back. That cannot be added as one more command, because today whatever
makes a sound owns the whole room until it ends. This document replaces that rule first and puts music on top.

gocalis is the house's audio service, and other programs use it. They decide what sounds, where, and when: the
automation rings the alarms, the assistant finds the music. gocalis decides how those sounds live together in a
room. So music, an alarm and a doorbell tone are the same request with a different *role*.

- [What a person experiences](#what-a-person-experiences)
- [Why today's model does not fit](#why-todays-model-does-not-fit)
- [The new model](#the-new-model)
- [Rules: who gives way to whom](#rules-who-gives-way-to-whom)
- [Conversation](#conversation)
- [Speaker output](#speaker-output)
- [Playbacks](#playbacks)
- [Using gocalis from another program](#using-gocalis-from-another-program)
- [Commands, events and settings](#commands-events-and-settings)
- [How each current operation moves over](#how-each-current-operation-moves-over)
- [When things go wrong](#when-things-go-wrong)
- [Order of work](#order-of-work)
- [Risks and what is not known](#risks-and-what-is-not-known)
- [Alternatives turned down](#alternatives-turned-down)
- [Decisions](#decisions)

## What a person experiences

| While music plays | The music |
|---|---|
| The wake word is heard | gets quieter at once |
| It was not the wake word | returns to its volume |
| It was: a command, the thinking, the answer | pauses, and fades back in after the answer |
| An announcement | gets quieter and plays on |
| An alarm or timer that another program rings | gets quieter until it is dismissed |
| A call | pauses; resumes if the call took less than 10 minutes, otherwise stays paused |
| "Stop" | stops what was on top when it was said: an alarm, else an announcement, else the music |
| "Quieter" | changes that room's volume; the voice never falls below a floor |
| Another station is asked for | is replaced |
| The room is chosen as the speaker in the Spotify app | starts there, and the app's buttons keep working |

Targets. They are goals to test against, not measurements:

| | Target |
|---|---|
| Wake word heard over the device's own music, at normal volume | 9 of 10 |
| Detection to quieter music | 0.3 s |
| False wakes in an evening of music | 1 at most |
| Dropouts heard in an hour | none |
| End of the answer to music back | 2 s |
| Calls, announcements, asks | as today |

Not in scope, because it belongs to the programs that use gocalis: when an alarm rings, what "play some jazz" or
"stop" means, libraries and playlists. Also out: music on cameras, doorbells and phone rooms.

## Why today's model does not fit

A node has one queue (`internal/brain/queue.go`) and one state (`internal/node`). Whoever holds the queue holds
the speaker, the microphone and the exchange with the person, all three, until it lets go.

| Today | What it costs |
|---|---|
| `IDLE` means both "nothing sounds" and "the wake word is on" (`nodeState` in `internal/runtime/runtime.go`) | a node that plays cannot be woken, unless an exception is made for each kind of sound |
| Two sounds never overlap outside a call | nothing can get quieter; it can only be cut |
| Five kinds of turn (`ordinary`, `exclusive`, `background`, `speech`, `overSpeech`) | each new behaviour adds a kind, and its exceptions to all the others |
| `Play` and `PlayStream` block, and each opens the speaker again | no continuous sound, a gap between two sounds, and no way to tell when a sample is heard |
| Clients work around it: the automation repeats a tone by sending it again and again, a timer can only be one sentence, a volume cannot be asked for | every program builds its own half of a player |
| No request has an id of its own in its answer (only `asr` and `ask` repeat a `context_id`) | a client guesses: the first event about the same node must be its answer |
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
   (ears open or not)            |   Playbacks    | +-------------------+
                                 | of the house   | |  Speaker output   |
                                 +----------------+ |  one per node     |
                                                    +-------------------+
```

- **Speaker output:** plays several sounds at once, each on a track with its own volume. It decides nothing.
- **Focus:** per node, which *layers* are active and what each does to the others. It touches no audio.
- **Conversation:** one exchange with a person, from the wake word to the end of the answer.
- **Playback:** something a client asked to hear: music, an alarm, a tone. It has a role, a place and a life of its
  own, which outlasts the command that started it.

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
| `alert` | what somebody has to react to: alarms, timers, a warning |
| `announcement` | a `tts` that answers nobody; a tone |
| `media` | music, radio, podcasts |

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

- Each layer has at most one holder per node.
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

`AudioNode.Play` goes. `PlayStream` stays as what a device does: it pulls one stream at the pace it plays. What gocalis
plays goes through the node's output, one for as long as the node is registered:

```go
package audionode

type Track int // Voice, Alert, Media

type Output interface {
	// Play starts src on a track and returns at once.
	Play(t Track, src PCM16Source, o PlayOptions) Playback
	// SetGain changes a track's level over ramp.
	SetGain(t Track, db float64, ramp time.Duration)
	// Audible tells whether anything can be heard, and if not, until when.
	Audible() (now bool, until time.Time)
}

type PlayOptions struct {
	Tap func(pcm []int16) // what the device gets: an echo canceller's reference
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

- **`hostmix`** mixes in gocalis, in the one stream that the device pulls. The stream is open while anything plays. A
  sound that plays alone is passed on as it is, so a voice on a camera sounds and starts as before. For the local
  sound card, cameras, doorbells, phone rooms and, at first, satellites.
- **The satellite's own**, where the music is a track on the device (below).

`meter` is replaced by `Heard`. A prompt and its chime stay joined into one sound (`promptSource`): on a camera two
sounds in a row are two streams, with a gap.

### Each device

| Device | Mixing | Rate | Connection | Music |
|---|---|---|---|---|
| Local sound card | gocalis | the sound's own; 48 kHz with music | open while something plays | yes |
| Satellite | on the device | 16 kHz now | always | yes |
| `rtc_stream` | gocalis | as today | held by the grant, as a turn holds it today; no idle sound is sent | no |
| `remote_room`, `telegram_call` | gocalis | as today | as today | no |

**Local sound card.** Ducking is as fast as the buffer between the mixer and the speaker is short. Today `aplay`
takes its audio through a pipe with the system's default size, which can hold seconds. The sink asks `aplay` for an
80 ms buffer and writes only when less than 60 ms waits in the pipe, which adds up to some 150 ms. (A pipe cannot be
made smaller than a memory page, and that is 16 KB on a Raspberry Pi 5.) The card's own clock paces the mixer, so
there is no drift to handle. Volume is applied in the mixer, before the device, so
the device's echo canceller sees what is really played.

**Satellite.** Over Wi-Fi, music needs seconds of buffer, and ducking has to be immediate. Only a mixer on the
device gives both.

- *gocalis to device:* binary frames get one leading byte for the track. Text messages keep the signs and gain
  `gain <track> <db> <ms>`, `pause media`, `resume media`, `flush <track>`. The device has two tracks, music and
  everything else: gocalis mixes an alert under a voice before it sends them, as neither needs a long buffer.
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

`PlayOptions` gets a start time for this. Each output knows its delay from hand-over to sound, plus a measured
offset in the configuration (`speaker.delay_ms`).

- **Messages:** a broadcast gets the grant of every room, waits up to 1 s for them, then gives all of them one
  start time. A room that is not ready by then starts when it can, as today. Clocks do not drift enough to matter
  in a few seconds.
- **Music:** over a song, two devices' clocks do drift apart, and something has to correct it all the time. That
  is what Snapcast and Sendspin do, and gocalis does not do it again. Their receiver becomes a source of the
  `media` track, under the same rules. Which one is decided at that point.

## Playbacks

```go
package playback

type Playback struct {
	ID        string
	RequestID string // the client's own
	Role      Role   // Announcement, Alert, Media: the layer it plays on
	Items     []Item // a URL, a file, a clip or a text, one after the other
	Loop      *Loop  // again and again, with a pause in between
	Max       time.Duration
	Volume    *int // instead of the room's
	FadeIn    time.Duration
	Rooms     []string
	State     State // waiting, playing, paused, retrying, ended
	Position  time.Duration
}
```

- A playback asks focus for its role's layer in each of its rooms, and follows the effects.
- **Several items** make a tone with words after it ("ding, the pasta is ready"), or an album. The next item is made
  ready while one plays, so there is no gap.
- **One room:** Pause really pauses, and keeps the position.
- **Several rooms, `media`:** the room with the conversation is muted and the others are ducked, so that it comes
  back in step with them.
- **A newcomer** on `media` takes the room from the one before. On `alert` and `announcement` it waits its turn.
- Nothing starts again by itself after gocalis restarts: music at three in the morning after a power cut is worse
  than silence. A client that wants an alarm back sends it again when `status` turns `online`.

**Sources.** An `ffmpeg` process per playback decodes a URL or a file to 48 kHz mono PCM, into a buffer of a few
seconds. It covers internet radio, files and podcasts, and has to be added to the image. Short clips and texts need
none. Commands come from outside, so:

- only `http` and `https`, and files below the folders in `playback.dirs`; `ffmpeg` gets the same protocol list;
- the URL is an argument, never part of a shell line;
- a limit of 4 streams, and the process ends with its playback.

### Spotify

Spotify is a requirement. It is not a URL to decode: each room is a speaker in the Spotify app (Spotify Connect), and the
app starts, skips and pauses the music. [go-librespot](https://github.com/devgianlu/go-librespot) is such a receiver:
it writes the sound to a named pipe and has an HTTP interface with events. One process runs per room that plays music.
It asks three things of the base:

- **A playback can begin without a command.** When the receiver says that it plays, gocalis opens a playback of the role
  `media` in its room. To focus it is the same as a radio, and it replaces one.
- **The source owns pause and position.** An effect that pauses is passed on to the receiver, so the app shows the truth
  and the song goes on where it was. Ducking stays in the mixer. A pause made in the app is the person's: the end of a
  conversation does not undo it.
- **Volume has one owner.** The receiver runs with external volume: the slider in the app moves the room's `volume`.

"Play some jazz on Spotify" is found by the client, as everything that has a meaning: it sends `play` with a
`spotify:` address as an item, and gocalis hands it to the room's receiver.

It needs a Spotify Premium account. The receiver is not made or supported by Spotify, so a change on their side can
break it until it is updated: the radio and files must not depend on it.

## Using gocalis from another program

### Who decides what

| The client | gocalis |
|---|---|
| when something sounds, where, and for how long | whether it can sound now, and what happens to the rest |
| its role: announcement, alert or media | what the role does to the others. A client cannot ask for "pause the music" or "ignore the call" |
| what the person meant ("stop", "five more minutes", "play jazz") | what was said, where, and what was sounding then |
| what to do when it could not be played | says so at once, with a reason |

There are three roles and no way to define more. Each program would otherwise bring its own idea of priority, and
the rules would again depend on who asks. `priority` still orders what waits on one layer.

### One request

`play` is the one command that makes a sound. `tts` stays as the short form for a single text.

```json
{
  "action": "play",
  "request_id": "alarm-7",
  "node_id": "living_room",
  "role": "alert",
  "items": [{"url": "http://automation.local/sounds/alarm.mp3"}, {"text": "Time to get up"}],
  "loop": {"pause_seconds": 2},
  "max_seconds": 600,
  "volume": 60,
  "fade_in_seconds": 20
}
```

An item is one of `url`, `file`, `audio_base64` or `text`, with a `title` if it has one. Everything but `items` and
the node is optional, and the role is `announcement` unless given. A loop needs an end: `max_seconds` is 600 if not
given, so an alarm whose client is gone does not ring for ever.

Every command takes a `request_id`, and every event that comes of it repeats it. A client no longer has to guess
which answer is its own, two programs do not take each other's, and the same holds over MQTT, WebSocket and HTTP.

### The life of a playback

| Event | |
|---|---|
| `play_started` | it can be heard. Carries `playback_id` |
| `play_changed` | paused, resumed, moved, another item |
| `play_completed` | it is over. `status`: `success`, `stopped`, `replaced`, `expired` (`max_seconds`), `unavailable` (the node is not there), `refused` (by the rules, with the `reason`), `error`. With `played_seconds` |

A request that cannot be played fails at once and does not wait for a node that is away, so an alarm can try another
room.

The retained `state/playbacks` lists what plays or waits in the house, with each `request_id`. A client that
restarts finds its own there again.

### Example: an alarm

1. The automation keeps the alarms. At seven it sends the request above.
2. The radio in that room gets quieter, and the alarm gets louder over 20 s.
3. Somebody says the wake word and "five more minutes". The alarm is silent while they speak. The `wake` event carries
   the text and `over: {"layer": "alert", "playback_id": "p-31", "request_id": "alarm-7"}`.
4. The automation knows its `alarm-7`, understands the sentence, sends `play_stop`, answers with a `tts` that names
   the conversation, and sets its own timer.
5. `play_completed` with `stopped`. The radio comes back.

gocalis never learns that this was an alarm. A device that cannot hear over its own sound still hears the wake word
in the pauses of the loop, if they are longer than its `auto_ask_capture_delay_seconds` (1.5 s) and the wake word
together: 4 s, say. If the automation is down the alarm does not ring:
gocalis keeps no schedule.

### What the automation can drop

| Now | Then |
|---|---|
| the loop that sends a tone again and again, and its bookkeeping | `loop`, `max_seconds`, `play_stop` |
| a table of open requests matched by node and order | `request_id` |
| a timer that says one sentence, once | `role: alert` with a tone and a text |
| `volume` taken and ignored | `volume` |
| sounds fetched and sent in base64 | `url` |

## Commands, events and settings

### New

| Command | |
|---|---|
| `play_pause`, `play_resume`, `play_stop` | with a `playback_id` or `request_id`, or a `node_id` for the music there |
| `play_move` `{"playback_id": "…", "node_ids": ["kitchen"]}` | the same playback, elsewhere, from the same position |
| `conversation_end` `{"conversation_id": "…"}` | no answer is coming |

### Changed

| | |
|---|---|
| all | take `request_id`, and repeat it in their events |
| `play` | takes `items`, `role`, `loop`, `max_seconds`, `volume`, `fade_in_seconds`; `audio_wav_base64` becomes an item |
| `tts` | takes `role` and `volume` too |
| `tts`, `ask` | take `conversation_id` |
| `wake` | carries `conversation_id`, and `over`: the layer that was on top when the wake word was said, paused music included, with its playback; empty if there was none |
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
  "roles": ["announcement", "alert", "media"]
}
```

`roles` is what the node can play, so that a client need not know the devices. `state/playbacks` holds the playbacks
of the house, as `state/intercom` holds the calls.

### Configuration

```yaml
playback:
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
| `play` (`ordinaryTurn`) | a playback, `announcement` unless it has another `role` |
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

Goes away: `internal/brain/queue.go`, `internal/node`'s states, `Speaking`, `StopSpeech`, `meter` and
`AudioNode.Play`. Nothing of it is kept beside the new code.

Outside the service, these read the room states and change with it: the dashboard (`web/src/App.jsx`,
`components/NodeGrid.jsx`, `components/EventLog.jsx`) and the Node-RED node `gocalis-wake-trigger`, whose status
does not follow the node today: it waits for a `state_change` event with `new_state`, and gocalis sends
`state_changed` with `state`. The automation has to send `conversation_id`, and its clips as `items`.

## When things go wrong

| What happens | What a person notices |
|---|---|
| The device drops off while something plays | music and alerts wait 60 s for it, then end as `unavailable`; an announcement ends at once |
| The stream breaks | silence, then the music again; tries for 2 minutes, then ends with `error`. An alert goes on with its next item, or the built-in chime when it has no other: an alarm must not fail because its sound does |
| The client that rings an alarm is gone | it rings until dismissed or `max_seconds`. The dismissal needs a client, or a button that sends `stop` |
| The client never answers a command | music returns after 20 s |
| The recognizer is slow or fails | ducked music returns with the refusal; as today, a failed check on a quiet node accepts |
| The wake word was not meant | the music dips for about half a second |
| The satellite's Wi-Fi stalls | up to 10 s are covered by its buffer |
| A call takes longer than 10 minutes | the music stays paused, and "resume" brings it back |
| gocalis restarts | the music is gone |

## Order of work

Each step goes live on its own and is used for a few days before the next. Steps 2 to 4 are the new base. Steps 2
and 3 change nothing a person notices; step 4 brings real alarms and timers.

1. **Test: wake word over music.** No code. Music from a second program on the local speaker, while its gocalis
   node is idle: the wake word 10 times at each of three volumes, then 30 minutes of songs for false wakes. gocalis's
   own sounds fail meanwhile, as the card is taken. The result sets `duck_db` and the volume music may have. If the
   device hears nothing at normal volume, steps 2 to 4 still stand, and step 5 is thought over.
2. **Speaker output.** `Output`, `hostmix` and the sinks. The queue and the states stay. Done when the tests pass
   and the delay from a `tts` to its first sound is no longer than now, on every kind of device.
3. **Focus.** The rules table replaces the queue and the kinds of turn.
4. **Conversation, and the interface for other programs.** Conversation ids and states, `request_id`, `node_state`,
   `play` with items, loops and the role `alert`, for clips and texts. The dashboard, the Node-RED nodes and the
   automation move with it, all at once.
5. **Music on the local speaker.** The role `media`, `ffmpeg`, `url` and `file`, volume by voice. The node has to declare
   `echo_cancellation`, which also opens its microphone during its own speech: barge-in and calls are tried again
   with it.
6. **Spotify on the local speaker,** as a speaker in the Spotify app and by voice.
7. **Music on the satellite,** Spotify included. Two tracks and the buffer in the firmware. Its wake word over music is
   tested first, as in step 1.
8. **Messages in sync,** with the offsets measured by recording two rooms with one microphone.
9. **Music in sync.**

### Tests

The tests of today describe behaviour that has to survive, and most name it without the queue. They move over with
their assertions unchanged, apart from the names of states:

- calls: `TestIntercomPreemptsTurn`, `TestIntercomRejectsSpeak`, `TestTheDoorSpeaksWhileTheCallWaits`,
  `TestIntercomHoldSetsNodeAside`;
- stop: all of `internal/brain/stop_test.go`;
- asks: `TestBargeInPreservesSpeechAndContinuesTurn`, `TestStopEndsAskAtAnyStage`, `internal/ask/callee_test.go`;
- wake word: `TestOneWakeWordOneRoom`, `TestTheWakeWordOverSpeechInTwoRooms`, `internal/runtime/wake_test.go`.

`queue_test.go` is rewritten against focus. New ones: every cell of the table; random sequences of claims, which
must leave nobody waiting and never two holders; two clients at once, each getting its own events and nobody else's;
the alarm example from end to end; the mixer against known samples (levels, ramps, no clipping); and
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
- **Alarms in gocalis.** It would need a schedule, days of the week, snoozing and a way to edit them, all of which the
  automation has. What it lacks is a way to ring one properly.
- **Letting clients set the effects** ("pause the others", "ignore the call"). Flexible for each program, and
  unpredictable for the person in the room as soon as there are two.
- **Ducking only, never pausing.** What is left of a singer's voice after echo cancellation can count as speech and
  keep the turn open, as a television did.
- **Snapcast or Sendspin as the base of everything.** They solve sync, which comes last, and know nothing of wake
  words, calls and answers. They fit below this design as sources.

## Decisions

Confirmed on 2027-01-01: the first option of each.

1. **During a conversation the music pauses** (or: only gets quieter).
2. **After a call the music returns if the call was shorter than 10 minutes** (or: always, or never).
3. **One volume per room, with a floor for the voice** (or: separate volumes for music and voice).
4. **Internet radio and files first, Spotify right after** (or: Spotify first). Spotify is a requirement.
5. **The automation changes together with step 4:** `conversation_id`, `request_id`, and alarms as alerts.
6. **Three fixed roles** for every program (or: roles that the configuration can add).
