# Music, and who has the speaker

Status: agreed on 2027-01-01. Steps 2 to 4 are built on `feature/audio-focus`, and not yet tried on the real devices;
music (step 5) is not built. The code described as "today" is `main` at 0a9acbb.

gocalis should play music the way a smart speaker does: it plays on while other things happen, gets out of the
way when somebody speaks, and comes back. That cannot be added as one more command, because today whatever
makes a sound owns the whole room until it ends. This document replaces that rule first and puts music on top.

gocalis is the house's audio service, and other programs use it. They decide what sounds, where, and when: the
automation rings the alarms and brings the music, from the radio or from Spotify. gocalis decides how those sounds
live together in a room, and does not know where they come from. So music, an alarm and a doorbell tone are the same request with a different *role*.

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
| A program sends music of its own accord (somebody chose the room in the Spotify app) | starts there, and is told when gocalis pauses it |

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
  +----------------+   claims the node  +------------------------+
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
- **Focus:** per node, what it is used for and what each use does to the others. It touches no audio.
- **Conversation:** one exchange with a person, from the wake word to the end of the answer.
- **Playback:** something a client asked to hear: music, an alarm, a tone. It has a role, a place and a life of its
  own, which outlasts the command that started it.

Two rules hold the design together:

1. No component looks at another's state to decide whether it may play. It asks focus, and follows what focus
   answers.
2. Whether the microphone is listened to does not depend on "idle". It depends on the conversation, and on
   whether the device can hear over its own sound.

## Rules: who gives way to whom

### Uses

A node is claimed for a *use*:

| Use | What it is |
|---|---|
| `call` | an intercom call in which people talk |
| `tone` | the sound of a call that waits for an answer. It fills a gap |
| `woken` | a conversation the person began, with the wake word |
| `asked` | a requested `ask` |
| `listening` | either of those two, while the person is to speak |
| `awaiting` | a conversation whose answer a client is working on |
| `replying` | a conversation that is being answered |
| `closing` | a conversation that is over unless something follows at once |
| `heard` | a sound that may be the wake word, until that is decided |
| `alert` | what somebody has to react to: alarms, timers, a warning |
| `announcement` | a `tts` that answers nobody |
| `clip` | a recording that answers nobody, as `play` sends |
| `media` | music, radio, podcasts |

### The table

What the use in the row does to the one in the column. "Waits" and "refused" are about one that comes later; the
rest about one that is there.

| | `media` | `alert` | `announcement` | `asked` | `woken` | `replying` | `tone` |
|---|---|---|---|---|---|---|---|
| `media` | ends it, in its place | | | | | | |
| `announcement` | ducks | ducks | waits | waits | waits, see below | waits | ends, waits |
| `alert` | ducks | waits | | | | | ends, waits |
| `heard` | ducks | ducks | waits | waits | | waits | ends, waits |
| `asked` | pauses | ducks | waits | waits | waits | waits | ends, waits |
| `woken` | pauses | ducks | **ends**, waits | waits | waits | **ends**, waits | ends, waits |
| `listening` | pauses | mutes | waits | waits | waits | waits | ends, waits |
| `awaiting` | pauses | ducks | waits | waits | | waits | ends, waits |
| `replying` | pauses | ducks | waits | waits | | waits | ends, waits |
| `closing` | pauses | | | | | | ends, waits |
| `tone` | pauses | waits | waits | waits | waits | waits | waits |
| `call` | pauses | ducks | ends, refused | ends, refused | ends, refused | ends, refused | ends, refused |

- **`awaiting` and `closing`** are ended by a new `woken`, and `closing` by any question or answer that follows. The
  answer to a conversation does not claim the node anew: the conversation has it, and its use changes.
- **Ducked:** 20 dB quieter, in 100 ms; back in 500 ms.
- **Paused:** the sound stops and keeps its position.
- **Muted:** the sound runs on unheard.
- **A `clip`** is like an `announcement`, in its row and its column, except that the wake word does not cut it: gocalis
  cannot know whether the recording says the wake word.
- **Whoever ends another** gets in once that one has let go.
- **What waits** goes by `priority`, then by arrival. Texts, clips and questions share one order, so that a client's
  `tts`, `tts`, `ask` stays in that order. A conversation begun by the wake word goes before all of them, and a call
  before that.
- **An announcement or an answer under way** is cut by the wake word where `kws.wake_while_speaking` is on. Where it is off the wake
  word is not listened for, as today. A requested `ask` waits for it to end.
- **In a live call,** the in-call options (`call_mode`, `kws.wake_in_call`) reach the node through its call and not
  through focus, as today.
- **A call that waits** claims `tone` for each of its tones, so the music would come back between two of them. Step 5
  adds a use for the whole wait.

The table is data, in one Go file, with a test that goes through every cell. A new behaviour is a changed cell,
not a new kind of turn.

### The component

```go
package focus

type Use int   // the table's rows
type Kind int  // Full, Duck, Mute, Pause, End

// Request waits until the rules let the claim in, or fails at once when they
// refuse it.
func (f *Focus) Request(ctx context.Context, c Claim) (*Grant, error)

// A Grant is held for as long as the node is in use.
func (g *Grant) Context() context.Context // ends with the cause
func (g *Grant) Effects() <-chan Kind     // what to do now; only the latest is kept
func (g *Grant) SetUse(Use)               // a conversation begins or stops listening
func (g *Grant) Release()
```

When several uses are active, the strongest effect wins: End, Pause, Mute, Duck, Full. Focus holds one lock per
node and calls nothing while it holds it.

What stays true, each with a test:

- Two uses that exclude each other are never in at once.
- A live call ends a requested `ask` and an announcement with `ErrPreempted`, and refuses new ones with
  `ErrIntercomActive`. It pauses music; it does not end it.
- Nothing starts over a command while a person is being listened to.
- Every claim that waits ends: let in, refused, cancelled, or with the node.

## Conversation

A conversation has an id and one state. It replaces the node's state and `signs.go`'s guesses.

| State | Music | Light | Ends when |
|---|---|---|---|
| `detected`: wake word heard, not confirmed | ducked | listening | confirmed, refused, or another room answers |
| `speaking`: gocalis asks or answers | paused | off | it has been heard |
| `listening` | paused | listening | the person pauses, or says nothing |
| `thinking`: speech becoming text | paused | thinking | there is a transcript |
| `awaiting`: the client works on the answer | paused | thinking | an answer, `conversation_end`, or 20 s |
| `closing` | paused | off | 1.5 s without a next question or answer |

### Answers belong to their question

The `wake` event carries a `conversation_id`. A `tts` or `ask` that names it is part of that conversation: it
plays at once, as part of it. A `tts` without it is an announcement, and waits until the conversation
is over.

A command that gets no spoken answer ("turn off the light") is closed with `conversation_end`, so the music comes
back at once and not after 20 s.

An answer may come after the 20 s, up to ten minutes: it opens its conversation again. One sent to another node than the one that
was spoken to is an announcement there.

This is the one place where clients **must** change together with gocalis. An automation that does not send the id
would have its answer held for up to 20 s.

A requested `ask` is a conversation too. It ends with its result, and the 1.5 s of `closing` cover what the
requester says next.

A stop ends the whole answer: what else waits to be said in that conversation goes with it.

### When the microphone is listened to

| | Device that hears over its own sound | Other devices |
|---|---|---|
| Wake word | no conversation is on (in a live call: only with `kws.wake_in_call`) | the same, and nothing of its own can be heard |
| Capture | the conversation listens, or barge-in is armed | the same, and nothing of its own can be heard |

"Can be heard" comes from the speaker output: from the first audible sample until the last one has left the device.
It replaces `SPEAKING` as the half-duplex gate. `auto_ask_capture_delay_seconds` stays what it is, the time between a
prompt and the capture after it, and is not part of the gate.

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

type Request struct {
	RequestID string   // the client's own name for it
	NodeIDs   []string // nil: every node that is always there
	Role      Role     // Announcement, Alert; with step 5 Media: what it claims its rooms for
	Items     []Item   // clips and texts, one after the other; with step 5 a stream
	Loop      *Loop    // again and again, with a pause in between
	Max       time.Duration
	Volume    int // percent
	FadeIn    time.Duration
	Priority  int
	InCall    brain.CallMode
}
```

Its state is `waiting` or `playing`. `paused`, a position and moving to other rooms come with the music.

- A playback claims each of its rooms for its role, and follows the effects.
- **Several items** make a tone with words after it ("ding, the pasta is ready"), or an album. The next item is made
  ready while one plays, so there is no gap.
- **Only an alert loops.** An announcement is heard in its turn, and one without an end would hold up all others.
- **Several rooms, for a message or an alert:** each room goes its own way, and the playback lasts as long as one does.
- **One room, `media`:** Pause really pauses, and keeps the position.
- **Several rooms, `media`:** the room with the conversation is muted and the others are ducked, so that it comes
  back in step with them.
- **A newcomer** on `media` takes the room from the one before. On `alert` and `announcement` it waits its turn.
- Nothing starts again by itself after gocalis restarts: music at three in the morning after a power cut is worse
  than silence. A client that wants an alarm back sends it again when `status` turns `online`.

### Music is a stream that a client sends

gocalis plays three things: a short clip, a text, and a **stream** of raw audio. It opens no address and no file, and
decodes no MP3. Radio, files, podcasts and Spotify are all the client's, and the same to gocalis.

A stream has a WebSocket of its own, `/api/stream`, with the access rules of the rest of the API. Commands stay where
they are, on MQTT or the other WebSocket.

1. The client opens it and says what comes:
   `{"node_id": "living_room", "role": "media", "request_id": "spotify-1", "sample_rate": 44100, "channels": 2}`.
2. gocalis claims the room and answers with the events of any playback: `play_started`, `play_changed`,
   `play_completed`.
3. The client sends the audio as binary messages, 16 bit little endian. gocalis buffers 1 s and then reads no further,
   so a client that sends faster than it plays is held up by the connection itself.
4. `{"action": "flush"}` drops what was sent and not heard: the next song, a seek. `{"action": "end"}` lets the rest
   play out.
5. The playback ends with the connection, so the music of a program that is gone does not go on.

**Who pauses.** When focus pauses the music, gocalis stops reading and says `play_changed` with `paused` and the
reason. What is in the buffer is kept. A client that does nothing is held up by the connection, and its music goes on
from there. One that knows its source pauses it too, and resumes it at `playing`. A pause that the *person* made, in an
app, is the client's: it sends nothing, and the end of a conversation does not undo it.

**Spotify**, which is a requirement, is then the automation's alone. A receiver such as
[go-librespot](https://github.com/devgianlu/go-librespot) makes each room a speaker in the Spotify app, writes the
sound to a pipe, and is controlled over HTTP. The automation sends that sound as a stream, pauses the receiver when
gocalis says so, flushes when the song is skipped, and turns the slider in the app into the room's `volume`. It needs a
Spotify Premium account, and the receiver is not made or supported by Spotify.

## Using gocalis from another program

### Who decides what

| The client | gocalis |
|---|---|
| when something sounds, where, and for how long | whether it can sound now, and what happens to the rest |
| its role: announcement, alert or media | what the role does to the others. A client cannot ask for "pause the music" or "ignore the call" |
| what the person meant ("stop", "five more minutes", "play jazz") | what was said, where, and what was sounding then |
| what to do when it could not be played | says so at once, with a reason |

There are three roles and no way to define more. Each program would otherwise bring its own idea of priority, and
the rules would again depend on who asks. `priority` still orders what waits.

### One request

`play` is the command for anything that is not an answer. `tts` stays for a text: an answer, or a short announcement.

```json
{
  "action": "play",
  "request_id": "alarm-7",
  "node_id": "living_room",
  "role": "alert",
  "items": [{"audio_base64": "UklGR…"}, {"text": "Time to get up"}],
  "loop": {"pause_seconds": 2},
  "max_seconds": 600,
  "volume": 60,
  "fade_in_seconds": 20
}
```

An item is an `audio_base64` (WAV or OGG/Opus, as `play` takes today) or a `text`. Everything but `items` and
the node is optional, and the role is `announcement` unless given. A loop needs an end: `max_seconds` is 600 if not
given, so an alarm whose client is gone does not ring for ever.

Every command takes a `request_id`, and every event that comes of it repeats it. (A call's events carry the one of the
`intercom` that began it; a plugin's events carry none.) A client no longer has to guess
which answer is its own, two programs do not take each other's, and the same holds over MQTT, WebSocket and HTTP.

### The life of a playback

| Event | |
|---|---|
| `play_waiting` | it is taken. Carries the `playback_id`, as all of them do |
| `play_started` | it can be heard |
| `play_changed` | paused, resumed, moved (step 5) |
| `play_completed` | it is over. `status`: `success`, `stopped`, `expired` (`max_seconds`), `unavailable` (the node is not there), `refused` (by the rules, with the `reason`), `error`, and with step 5 `replaced`. With `played_seconds` |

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
   the conversation, and sets its own timer. For a plain "stop" it need not look: `stop` with the `conversation_id`.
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

## Commands, events and settings

### New

| Command | |
|---|---|
| `play_stop` | with a `playback_id` or `request_id`; answered with `stop_completed`. What sounds in a room is stopped with `stop` |
| `play_pause`, `play_resume` (step 5) | the same, or a `node_id` for the music there |
| `play_move` (step 5) `{"playback_id": "…", "node_ids": ["kitchen"]}` | the same playback, elsewhere, from the same position |
| `conversation_end` `{"conversation_id": "…"}` | no answer is coming |

### Changed

| | |
|---|---|
| all | take `request_id`, and repeat it in their events |
| `play` | takes `items`, `role`, `loop`, `max_seconds`, `volume`, `fade_in_seconds`; `audio_wav_base64` becomes an item. `volume` is in percent of full, and with step 5 of the room's |
| `tts`, `ask` | take `conversation_id` |
| `wake` | carries `conversation_id`, and `over`: the layer that was on top when the wake word was said, paused music included, with its playback; empty if there was none |
| `stop` | with a `conversation_id`, stops what `over` says. Without one (a button), stops the topmost of conversation, alert, announcement, media. `"layer"` names one, or `"all"`. `"queued"` as today. Never a call |
| `set` (step 5) | takes `volume` (0 to 100) and `volume_by` (-100 to 100); kept in the `state_file` like `wake` |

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
  "settings": {"wake": true},
  "conversation": {"id": "c-81", "state": "listening"},
  "sounding": ["alert"],
  "roles": ["announcement", "alert"]
}
```

`roles` is what the node can play, so that a client need not know the devices. `call` is `live` or `ringing`, and missing
otherwise. `state/playbacks` holds the playbacks
of the house, as `state/intercom` holds the calls.

### Configuration (step 5)

```yaml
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
| `tts` (`speechTurn`) | `announcement`; with a `conversation_id`, part of that conversation |
| `play` (`ordinaryTurn`) | a playback: `clip` (`announcement` when it has texts only) unless it has another `role` |
| `ask` (`ordinaryTurn`) | `asked` |
| Wake word turn (`overSpeechTurn`) | `heard` from the detection on, `woken` once confirmed |
| Intercom (`exclusiveTurn`) | `call` |
| Ring-back tone (`backgroundTurn`) | `tone` |
| `AcquireNode` and its three variants | one `Acquire` with a claim |
| `Turn` | the same name: a grant with its node connected, and answered where somebody has to |
| `nodeQueue.expect`, `over` (a broadcast still being synthesized) | `Focus.Expect` |
| `Speaking()`, `StopSpeech()` | the holder of `announcement` |
| `IDLE`, `LISTENING`, `PROCESSING`, `CHALLENGING` | states of the conversation |
| `SPEAKING` | `sounding`, and `Audible` for the half-duplex gate |
| `INTERCOM`, `RINGING` | `call`, and the call's own state |
| `signs.go` | a function from the conversation's state to the light |
| the runtime's `wakePending` and `continuing` flags | kept: they are about the runtime's own capture, not about who has the room |
| `CallLine.Play`, `Hold` | kept: how the in-call cells of the table are carried out |

Goes away: `internal/brain/queue.go`, `internal/node`, `StopSpeech`, `meter` and `AudioNode.Play`. Nothing of it is kept beside the new code.

Outside the service, these read the room states and change with it: the dashboard (`web/src/App.jsx`,
`components/NodeGrid.jsx`, `components/EventLog.jsx`) and the Node-RED node `gocalis-wake-trigger`, whose status
does not follow the node today: it waits for a `state_change` event with `new_state`, and gocalis sends
`state_changed` with `state`. The automation has to send `conversation_id`, and its clips as `items`.

## When things go wrong

| What happens | What a person notices |
|---|---|
| The device drops off while something plays | music and alerts wait 60 s for it, then end as `unavailable`; an announcement ends at once |
| The client's stream stalls | silence, then the music again; after 10 s without audio while it plays, it ends with `error` |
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
5. **Music on the local speaker.** The role `media`, `/api/stream`, and the volume. The node has to declare
   `echo_cancellation`, which also opens its microphone during its own speech: barge-in and calls are tried again
   with it.
6. **The automation's sources:** internet radio and files first, Spotify right after. Nothing changes in gocalis.
7. **Music on the satellite.** Two tracks and the buffer in the firmware. Its wake word over music is tested first, as in
   step 1.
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
| **Volume of music against the voice** | Stations differ in loudness. The client may have to level them |

## Alternatives turned down

- **gocalis fetches and decodes the music** (`url`, `file`, an `ffmpeg` per playback, a Spotify receiver per room). One
  program less to keep running for a radio. But gocalis would have to know each source, its accounts and its failures, and
  open addresses that come from outside. The price of a stream is that every client decodes for itself.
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

Decided later: **gocalis knows nothing of Spotify, radio or files.** It accepts a stream, and the automation has the
sources.
