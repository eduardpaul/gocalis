# Modern Go Speech Agent Proxy (`gocalis`)

This project implements a Go-based local Speech/AI Service proxy utilizing the **Pion WebRTC** library and the **Sherpa-ONNX** local inference engine.

It exposes four main speech modules decoupled behind clear interfaces:
- **TTS (Text-to-Speech)**: High-quality **VITS** or **Supertonic 3** voice models, backed by an **internal sequential worker queue** to prevent CPU thrashing.
- **ASR (Automatic Speech Recognition)**: Quantized **Whisper Tiny**, **Moonshine** or **NeMo FastConformer transducer** speech-to-text models.
- **Wake Word (Keyword Spotting)**: Per node (`kws.engine`), the streaming **Sherpa-ONNX KWS** keyword spotter or a **LiveKit WakeWord** network trained for the wake word.
- **Speaker ID (Speaker Identification/Verification)**: Local speaker biometric fingerprinting using **WeSpeaker CAM++** embedding models.

Additionally, it runs an embedded **Node-RED WebSocket Server API**, allowing automation platforms to trigger speech commands (TTS, ASR, Speaker ID) and subscribe to live voice events (Wake Word triggers, Speaker matches).

---

## 🏗️ Go Architecture Layout

The codebase separates concerns into decoupled, testable packages with clear interface boundaries:

```
gocalis/
├── cmd/
│   └── main.go           # Unified Speech Proxy CLI (supports 'webrtc' and 'demo' channels)
├── internal/
│   ├── ai/
│   │   ├── speech.go     # Speech TTS & ASR package (sequential TTS worker queue, interfaces)
│   │   ├── wake.go       # Wake Word detector package (WakeDetector & WakeStream interfaces)
│   │   └── speaker.go    # Speaker Identification package (SpeakerIdentifier & SpeakerStream interfaces)
│   ├── brain/            # Central orchestrator: the nodes, conversations, and what "set" changed per node (settings.go)
│   ├── config/
│   │   └── config.go     # YAML Configuration module (parsing config.yaml and overrides)
│   ├── focus/            # Who has a node's speaker and microphone: one table of rules
│   ├── go2rtc/           # The part of go2rtc's HTTP API gocalis depends on (routes, stream listings)
│   ├── hostmix/          # Mixes what a node sounds into the one stream its device plays
│   ├── logx/             # log_level: debug lines
│   ├── playback/         # What "play" begins: items, alerts, loops
│   ├── plugin/, plugins/ # Optional parts switched on in config.yaml (satellite, remote_room, telegram_call)
│   ├── protocol/         # Commands (the action table) and events shared by every transport
│   ├── runtime/          # One node end to end, whatever its transport: VAD, wake word, turns
│   ├── server/
│   │   └── websocket.go  # Node-RED WebSocket API server (handles request routing & events)
│   └── webrtc/
│       └── client.go     # WebRTC Client package (Pion client, websocket signaling, PCMU encoding)
├── config.yaml           # Global configurations and device (node) overrides
├── docker-compose.yaml   # Docker environment configuration (maps /dev/snd, runs host network)
├── Dockerfile            # Container image builder (installs ALSA, bzip2, Go 1.26)
├── go.mod                # Go module descriptor
├── go.sum                # Go dependency lockfile
├── README.md             # Project documentation (this file)
└── models/               # Subdirectory containing ASR, TTS, Wake and Speaker ONNX model files
```

---

## 🧠 Architectural Interfaces

All AI modules are decoupled using clean interfaces that natively support both **file** (disk) and **stream** (live buffer) modes:

### 1. TTS (Text-to-Speech with Queue Serialization)
*   **File Output**: `SynthesizeToFile(ctx context.Context, text string, outputPath string, opts JobOptions) error` — submits task to queue, waits, and saves WAV to disk.
*   **Stream Output**: `SynthesizeToStream(ctx context.Context, text string, opts JobOptions) (AudioStream, error)` — submits the task to the queue and returns a stream reader (`ReadPCM16(ctx, chunkSize)`) **before** synthesis finishes. The text is synthesized one sentence at a time, so the first plays while the next ones are still to be made. Where the voice makes audio slower than it plays (Supertonic on one thread of a Raspberry Pi 5), the start is held back just long enough, by the pace of the sentences before, for the rest to be ready in time: later than the first sentence, sooner than the whole of a text of several, and without silences in the middle. What separates two sentences is told by the form of the text alone (punctuation, line breaks); where that leaves a doubt ("Sr. García") they stay together, and one over 300 characters is cut at a comma or a space. The brain's single-node `Speak` path hands the stream to the node's output, which plays it as it arrives.
*   *Scheduling*: Priority is carried by `JobOptions` (a submission/scheduler concern) rather than leaking into the domain method signatures.
*   *Optimization*: The synthesizer implements an internal **priority worker queue** with bounded, stable priority admission. Concurrent requests (e.g. from multiple audio nodes or Node-RED automation) are serialized automatically so the heavy ONNX synthesis runs one job at a time (preventing CPU thread thrashing and latency spikes). Each sentence of a streamed text is a job of its own, so more urgent speech gets in between two of them. Synthesis never waits for playback: with about eight seconds of audio ready the next sentence is left for later, and the worker goes on to other work. A cancelled text stops after the sentence under way at the latest. Files and the phrase cache are made of the whole text in one job. Broadcast commands synthesize once and share immutable PCM across nodes.

### 2. ASR (Speech-to-Text)
*   **Samples Input**: `TranscribeSamples(ctx context.Context, samples []float32, sampleRate int, opts JobOptions) (string, error)` — transcribes an in-memory PCM buffer (resampling to 16 kHz when needed). This is the primary path used by the live `/ask` capture flow (no temp-WAV round-trip).
*   **File Input**: `TranscribeFile(ctx context.Context, filePath string, opts JobOptions) (string, error)` — thin wrapper that reads a WAV file and calls `TranscribeSamples`.
*   **Stream Input**: `CreateStream() (TranscriptionStream, error)` — initializes a live, chunk-based PCM receiver (`AcceptAudio`) transcribing on-the-fly.

### 3. Wake Word Detection (KWS)
*   **File Input**: `DetectInFile(filePath string) (bool, string, error)` — inspects a WAV file to check if keywords were spoken.
*   **Stream Input**: `CreateStream(onDetected func(string)) (WakeStream, error)` — creates a live PCM receiver (`AcceptAudio`) triggering a callback when a wake keyword matches the stream.

### 4. Speaker Identification (Speaker ID)
*   **Samples Input**: `IdentifySamples(samples []float32, sampleRate int) (string, error)` — matches an in-memory PCM buffer against registered speaker profiles (used by the live capture flow, no temp-WAV round-trip).
*   **File Input**: `IdentifyFile(filePath string) (string, error)` — thin wrapper that reads a WAV file and calls `IdentifySamples`.
*   **Stream Input**: `CreateStream(onSpeakerIdentified func(string)) (SpeakerStream, error)` — creates a live PCM receiver (`AcceptAudio`) triggering a callback when a known speaker profile is recognized in real-time.

---

## 🔌 Node-RED WebSocket API Protocol

The embedded WebSocket server listens at `/ws` (default port: `:9090`) and complies with the expected `node-red-contrib-gocalis` node properties.

### 1. Commands (Node-RED -> Go Proxy)

Every command takes a `request_id`, a name of the client's own choosing of up to 256
bytes. Every event that comes of the command repeats it, over whatever transport, so a
client knows its own answers from those of another program. Two exceptions: the events
of a plugin carry none, and those of a call carry the one of the `intercom` that began it.

*   **TTS command** (single node):
    ```json
    {
      "action": "tts",
      "node_id": "living_room",
      "text": "Hola, bienvenido a casa."
    }
    ```
    Returns:
    ```json
    {
      "event": "tts_completed",
      "node_id": "living_room",
      "status": "success"
    }
    ```
*   **TTS command** (all registered nodes simultaneously):
    ```json
    {
      "action": "tts",
      "node_id": "all",
      "text": "Hola, bienvenido a casa."
    }
    ```
    Returns:
    ```json
    {
      "event": "tts_completed",
      "node_id": "all",
      "status": "success"
    }
    ```
*   **ASR command**:
    ```json
    {
      "action": "asr",
      "node_id": "living_room",
      "audio_file": "received_audio.wav"
    }
    ```
    Returns:
    ```json
    {
      "event": "asr_completed",
      "node_id": "living_room",
      "status": "success",
      "text": "hola bienvenido a casa"
    }
    ```
*   **Speaker ID command**:
    ```json
    {
      "action": "speaker_id",
      "node_id": "living_room",
      "audio_file": "received_audio.wav"
    }
    ```
    Returns:
    ```json
    {
      "event": "speaker_id_completed",
      "node_id": "living_room",
      "status": "success",
      "speaker": "eduardo"
    }
    ```

*   **Stop command** (`"all"`: every node):
    ```json
    {
      "action": "stop",
      "node_id": "kitchen"
    }
    ```
    Returns (`stopped`: whether there was anything to stop, `node_ids`: where):
    ```json
    {
      "event": "stop_completed",
      "node_id": "kitchen",
      "node_ids": ["kitchen"],
      "status": "success",
      "stopped": true
    }
    ```
    It cuts short what the node sounds, also while the node is still connecting or
    ringing: the topmost of `conversation` (an `ask`, a command being taken or
    answered), `alert`, `announcement` and `media`. `layer` names one of these, or
    `"all"`. What waits for the node stays and follows; `"queued": true` drops it too.
    An idle node is not an error, an unknown one is. An intercom call, and what is said
    inside one (`call_mode`), goes on: that is `intercom_stop`. Stop works however busy
    gocalis is.

    `{"action": "stop", "conversation_id": "…"}` stops instead what the wake word of that
    conversation was said over. It is what a person means by "stop": see
    [Conversations](#conversations). To stop one playback, `play_stop`.

    The request that was cut completes with status `stopped`: a `tts` or `play`
    with about how much of it was heard, an `ask`, or the `wake` of a turn the wake
    word started (`auto_ask`), without a transcription. A
    broadcast stopped on some of its nodes plays on and succeeds on the others.
    ```json
    {
      "event": "tts_completed",
      "node_id": "kitchen",
      "status": "stopped",
      "played_seconds": 2.4
    }
    ```
    What the device itself has already taken is still heard: up to 0.2 s on a
    `satellite`, and as much as go2rtc and the camera hold on an `rtc_stream`
    talkback.
*   **Play command** and **`play_stop`**: see [Playbacks](#playbacks).
*   **`conversation_end`**: see [Conversations](#conversations).

### Playbacks

`play` has recordings and texts heard, one after the other, on a node (`node_id`), on
several (`node_ids`) or on every one that is always there (`"node_id": "all"`):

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

| Field | |
|---|---|
| `items` | up to 16: `audio_base64`, a WAV (PCM16) or Ogg Opus file, or `text`. Together at most 8 MiB |
| `role` | `announcement` (the default): heard in its turn, and not while somebody talks with the node. `alert`: what somebody has to react to, such as an alarm or a timer. It sounds at once, quieter under what is being said, in a call too, and is silent while somebody speaks to the node. A second alert waits for the first |
| `loop` | repeats an alert, with `pause_seconds` of silence in between |
| `max_seconds` | ends the playback so long after its first sound, at most 4 h. A loop ends after 600 if nothing is said, so the alarm of a program that is gone does not ring for ever |
| `volume`, `fade_in_seconds` | in percent of full, which is the default, and how long it takes to get there |
| `priority` | among what waits for the node |
| `call_mode` | for an announcement, as in `tts` |

A playback outlives its request and tells of itself with events. Each carries its
`playback_id`, `request_id`, `role` and `node_ids`:

| Event | |
|---|---|
| `play_waiting` | it is taken, and waits for its turn or its node |
| `play_started` | it can be heard |
| `play_completed` | it is over. `status`: `success`, `stopped`, `expired` (`max_seconds`), `unavailable`, `refused` or `error`. `reason`: `not_ready` (no such node, or not up), `unanswered`, `hung_up` or `call` (the node is in an intercom call, or was taken by one). `played_seconds`: about how much was heard |

What cannot be played says so at once, so that a program can try another room. A
playback in several rooms goes on as long as it does in one of them. An alert whose
device drops off while it sounds waits up to a minute for it. A request that is not
valid is answered with `error` instead.

`{"action": "play_stop", "request_id": "alarm-7"}`, or with the `playback_id`, ends it in
every room. It is answered with `stop_completed`, and the playback itself with
`play_completed`.

`GET /api/playbacks` and the retained `gocalis/state/playbacks` list what plays or waits,
so a program that restarts finds its own again. After a restart of gocalis there are none.

### Conversations

From the wake word to the end of the answer, a node is in a conversation. Its id is in the
`wake` event (`conversation_id`), and in `ask_completed`.

- A `tts` or `ask` that names it is part of it and is heard at once. An answer that comes
  later than the 20 s below, up to ten minutes, begins it again.
- A `tts` without it is something else: it waits until nobody is talking with the node.
  After a command gocalis waits up to **20 s** for an answer, so an answer sent without the
  id is heard after that.
- `{"action": "conversation_end", "conversation_id": "…"}` says that no answer is coming
  ("turn off the light"). What waits goes on at once. Nothing answers it.
- `over` in the `wake` event tells what the node was sounding when the wake word was said:
  `{"layer": "alert", "playback_id": "p-31", "request_id": "alarm-7"}`, where `layer` is
  one of those of `stop`. It is missing when there was nothing.

So for an alarm, a program plays it as an `alert` that loops. When a `wake` brings "stop",
it sends `stop` with the `conversation_id`; when it brings "five more minutes", it finds its
`alarm-7` in `over`, sends `play_stop`, answers with a `tts`, and sets its own timer. gocalis
knows nothing of alarms.

### 2. Events Broadcast (Go Proxy -> Node-RED)
*   **Wake word trigger**:
    ```json
    {
      "event": "wake",
      "node_id": "front_door",
      "keyword": "hola",
      "conversation_id": "c-81"
    }
    ```
*   **Wake word refused** (with `kws.verify`: the ASR did not hear the wake word in the audio the spotter fired on; no turn starts):
    ```json
    {
      "event": "wake_rejected",
      "node_id": "front_door",
      "keyword": "AMBROSIO",
      "detector": "spotter",
      "reason": "no_match",
      "text": "pon la alfombra en el pasillo"
    }
    ```
    `reason` `own_voice` means that gocalis was saying the wake phrase itself, and
    `unverified` that the check failed while the node was saying something.
*   **Speaker identified**:
    ```json
    {
      "event": "speaker_identified",
      "node_id": "front_door",
      "speaker": "eduardo"
    }
    ```

---

## 📡 MQTT Transport

The same command executor and event bus used by the WebSocket server are exposed over MQTT. Enable it in `config.yaml` under the `mqtt` section.

### Command Topics (Node-RED/HA -> Gocalis)

Publish JSON payloads to:

*   `gocalis/cmd/tts`
    ```json
    {
      "node_id": "all",
      "text": "Hola, bienvenido a casa."
    }
    ```
*   `gocalis/cmd/asr`: a file in gocalis's working directory (`audio_file`, WAV),
    or the audio itself in the message (`audio_base64`: a WAV or Ogg Opus file,
    such as a Telegram voice note; at most 120 s and 8 MiB). With
    `audio_base64`, `node_id` needs not be a node: it and `context_id` come back
    in the answer (`asr_completed`, or `error`), so a caller can match it. Use a
    low `priority` (below the wake nodes'): the recording is transcribed in
    pieces of at most 8 s, cut at pauses, one job each, so a spoken command
    waits for one piece at most.
    ```json
    {
      "node_id": "living_room",
      "audio_file": "received_audio.wav"
    }
    ```
    ```json
    {
      "node_id": "telegram_voice",
      "context_id": "voice-1a2b",
      "priority": -1,
      "audio_base64": "T2dnUwACAAAAAAAAAAA…"
    }
    ```
*   `gocalis/cmd/speaker_id`
    ```json
    {
      "node_id": "living_room",
      "audio_file": "received_audio.wav"
    }
    ```
*   `gocalis/cmd/ask`, `gocalis/cmd/play`, `gocalis/cmd/play_stop`, `gocalis/cmd/stop` and `gocalis/cmd/conversation_end` take the same payloads as over WebSocket.
*   `gocalis/cmd/intercom`
    ```json
    {
      "node_ids": ["front_door", "telegram"],
      "duration_seconds": 120,
      "wait": true,
      "wait_seconds": 90,
      "wait_tone": true
    }
    ```
    `node_ids` may also name an app that is in a call (its remote id, e.g.
    `"maria"`): the nodes then join that app's call
    (`{"node_ids": ["maria", "living_room"]}`). The rest is optional and only
    counts for a new call (see [Intercom](#intercom)): `wait` has it wait for
    somebody to answer it (then `node_ids` may be a single node:
    `{"node_ids": ["front_door"], "wait": true}`), `wait_seconds` is how long
    a call that waits does before it ends unanswered, and `wait_tone` plays a
    ring-back tone to its nodes meanwhile.
*   `gocalis/cmd/intercom_leave` (one participant leaves its call) and `gocalis/cmd/intercom_stop` (the call of that participant ends). `node_id` is a node or an app's remote id.
    ```json
    {
      "node_id": "front_door"
    }
    ```
*   `gocalis/cmd/set`: changes settings of a node while gocalis runs
    (`node_id` `all`: every node that has them). `settings` is an object; a key
    gocalis does not know is refused. The one setting there is today:
    *   `wake` (`true`/`false`): the node's wake word. Off, a detection is
        ignored: no reply, no chime, no event, and `kws.asr_fallback` stops
        transcribing. For quiet hours: gocalis knows no schedule, the house's
        automation does.

    What is set is kept by node id, not by the node being up: a `set` sent
    before the node is ready is taken and applied when it comes up, and with
    `state_file` in `config.yaml` it is kept across restarts (without it,
    gocalis starts every node from its configuration). Commands of this kind
    take effect in the order they are sent. Answered by
    `gocalis/event/settings_changed` per node, which carries the node's
    settings now (`{"node_id": "living_room", "settings": {"wake": false}}`),
    or by `error` (an unknown node, a node without a wake word); the same
    settings are in `GET /api/nodes` and in the retained
    `gocalis/state/node/<id>`.
    ```json
    {
      "node_id": "living_room",
      "settings": {"wake": false}
    }
    ```
*   `gocalis/cmd/sound`: switches a node's sound meter on for `seconds` (default
    600, at most 4 h) or off; only nodes with `sound.enabled`. Answered by
    `gocalis/event/sound_state` or `error`. See
    [Sound meter](#sound-meter-lights-that-follow-the-music).
    ```json
    {
      "node_id": "camara-patio-trasero",
      "enabled": true,
      "seconds": 600
    }
    ```
*   `gocalis/cmd/plugin`
    ```json
    {
      "plugin": "telegram",
      "command": "hangup"
    }
    ```

### Event Topics (Gocalis -> Node-RED/HA)

Events are published to `gocalis/event/<event_type>`, for example:

*   `gocalis/event/node_state`: what a node is doing, at every change. What is missing it
    is not doing.
    ```json
    {
      "event": "node_state",
      "node_id": "living_room",
      "ready": true,
      "settings": {"wake": true},
      "conversation": {"id": "c-81", "state": "listening"},
      "sounding": ["alert"],
      "roles": ["announcement", "alert"]
    }
    ```
    `conversation.state` is `detected`, `speaking`, `listening`, `thinking` (speech becoming
    text), `awaiting` (the answer) or `closing`. `sounding` lists the layers of `stop` that
    sound, or are about to. `call` is `live` in an intercom call and `ringing` while somebody
    is to answer the node. `roles` are what the node can play.
*   `gocalis/event/play_waiting`, `play_started`, `play_completed` (see [Playbacks](#playbacks))
*   `gocalis/event/wake` (`detector`: what heard the wake word, `spotter` or,
    with `kws.asr_fallback`, `recognizer`)
    ```json
    {
      "event": "wake",
      "node_id": "front_door",
      "keyword": "hola",
      "detector": "spotter"
    }
    ```
*   `gocalis/event/node_ready` when a node is up and `gocalis/event/node_gone`
    when it is not any more (a plugin's node taken out, a node that failed to
    start); both carry the node's `settings`. Every node raises them, with or
    without a wake word.
    ```json
    {
      "event": "node_ready",
      "node_id": "living_room",
      "status": "success",
      "settings": {"wake": true}
    }
    ```
*   `gocalis/event/sound` (a reading every `sound.interval_ms` while the meter
    is on) and `gocalis/event/sound_state` (`enabled`; see
    [Sound meter](#sound-meter-lights-that-follow-the-music))
*   `gocalis/event/asr_completed` (`context_id`: the request's, if it had one)
    ```json
    {
      "event": "asr_completed",
      "node_id": "living_room",
      "status": "success",
      "text": "hola bienvenido a casa"
    }
    ```

### Retained state topics (for apps that come and go)

*   `gocalis/status`: `online` or `offline`, retained. The broker publishes
    `offline` (last will) if gocalis goes away without saying so.
*   `gocalis/state/intercom`: the calls in progress, retained and republished
    on every intercom event, so an app that subscribes learns at once whether
    somebody is at the door:
    ```json
    {"calls": [{"call_id": "call-7", "node_ids": ["front_door", "telegram"], "remote_ids": ["maria"],
                "ringing_ids": ["telegram"], "ringing": false, "started_at": 1764766800,
                "remaining_seconds": 284.2}]}
    ```
    `ringing` tells that the call still waits for somebody to answer it;
    `ringing_ids`, the nodes of `node_ids` still being rung (to start it, or
    to join it once it runs); `wait_remaining_seconds`, while it waits with a
    deadline, how long until it gives up.
*   `gocalis/state/playbacks`: what plays or waits to, retained and republished on every
    playback event:
    ```json
    {"playbacks": [{"playback_id": "p-31", "request_id": "alarm-7", "role": "alert",
                    "state": "playing", "node_ids": ["living_room"]}]}
    ```
*   `gocalis/state/node/<id>`: one per node, retained and republished when
    the node comes up or goes, on every `set` and whenever it does something else.
    It is what `node_state` and `GET /api/nodes` say. `settings` holds what `set`
    can change on it, as it is now (empty for a node without a wake word);
    before the node is up, what it will start with. Removed (an empty
    retained message) once gocalis closes:
    ```json
    {"node_id": "living_room", "ready": true, "settings": {"wake": true}, "roles": ["announcement", "alert"]}
    ```

MQTT commands are not subject to `security.clients`: whoever can publish to
`gocalis/cmd/...` can run them. Limit an app's broker user with ACLs (for
example: publish `gocalis/cmd/intercom`, `gocalis/cmd/intercom_leave` and
`gocalis/cmd/intercom_stop`; subscribe `gocalis/status`, `gocalis/state/#` and
`gocalis/event/intercom_+`), because other events carry transcripts and
recordings.

---

## Build and run

The runtime image contains a compiled Go executable, the embedded dashboard and the required native inference/audio libraries. It does not contain a Go toolchain. Configure model paths and nodes in `config.yaml`, and place the matching artifacts under `models/` before starting the service. Missing files are reported before native model initialization.

```bash
docker compose up -d --build app
docker compose logs -f app
```

Compose mounts only configuration and models, so repository mounts cannot hide the embedded dashboard. It uses host networking for WebRTC and maps `/dev/snd` for local ALSA nodes. For a deployment using only WebRTC, remove the `devices` entry if the host has no sound devices. `privileged` mode is unnecessary.

The default dashboard is at `http://localhost:8080`; the automation WebSocket is `ws://localhost:9090/ws`. Out of the box the HTTP/WebSocket APIs are open to anybody on the network, so a first setup works without credentials. Configure `security.auth_token` to require a bearer token for controls and both event sockets. Enter it in the dashboard's access-token field; it is stored for the current browser tab. The status endpoints remain public.

`security.clients` gives callers (a phone with the app) tokens of their own:

```yaml
security:
  auth_token: ""                  # shared token: may do everything
  clients:
    - name: maria                 # her participant id in intercom calls
      token: "a-long-random-token-for-maria"
      scopes: ["intercom"]        # default ["*"]: everything
      nodes: ["front_door", "living_room"]   # default: every node (needs scopes ["intercom"])
```

| Scope | Allows |
| --- | --- |
| `*` (default) | Everything, like `auth_token`. |
| `intercom` | Joining calls (`/api/intercom/ws`, `/api/intercom/rtc`), `/api/intercom/config`, `/api/intercom/calls`, and `intercom`, `intercom_leave`, `intercom_extend` and `intercom_stop` through `/api/execute`. No TTS, ask, play, plugins or event streams. |

`nodes` limits the nodes a client can call, invite or name in `/api/execute`,
and the calls it can act on (a remote it names must be in a call with only
those nodes); `/api/intercom/calls` and its call's messages show it only those
nodes. It is only for clients with `scopes: ["intercom"]`, since the rest of
the API is not limited by node. With clients configured and no `auth_token`,
only the clients get in. A client's participant id is its name, whatever the
request says, and nobody else can take that name (nor `all` or `web-...`).

## Container-based testing

The separate `test` image includes Go, native development libraries, tests and dashboard assets. No host Go installation or audio hardware is required for unit tests:

```bash
docker compose --profile test run --rm --build test
docker compose --profile test run --rm test go vet ./...
docker compose --profile test run --rm test go test -race -count=1 ./internal/ask ./internal/brain ./internal/webrtc
```

The default test command runs the whole suite with the race detector. The tests use in-memory audio and model stand-ins; real recognition accuracy, echo cancellation and go2rtc delivery still require the configured models and representative hardware.

For local frontend work:

```bash
npm --prefix web ci
npm --prefix web run lint
npm --prefix web run build
mkdir -p internal/webserver/dist
cp -r web/dist/. internal/webserver/dist/
```

## Configuration and command contracts

Configuration rejects unknown YAML fields, duplicate node IDs and invalid durations, rates and URLs. ASR explicitly selects `models.asr.engine: whisper`, `moonshine` or `nemo_transducer`; Moonshine uses a merged decoder. Whisper uses `models.asr.language` (default `es`). `nemo_transducer` runs a NeMo FastConformer transducer (for Spanish, `sherpa-onnx-nemo-fast-conformer-transducer-es-1424-int8` from sherpa-onnx's `asr-models` release) and needs `encoder`, `decoder`, `joiner` and `tokens`; the model is single-language, so it ignores `models.asr.language`, which the wake word check still uses. On a Raspberry Pi 5 it decodes a 2–3 s Spanish command in about 0.15 s, against 3–4 s for Moonshine base-es, with the same or better accuracy. Its text has capitals and punctuation, which the wake word check ignores. TTS selects `supertonic` with `model_dir`, or `vits` with `model`, `tokens` and `data_dir`. There is no filename-based engine detection.

The speaker challenge key is `challenge_init_prompt`. Local capture is mono 16 kHz. Unused `channels`, `chunk_size`, `rtsp_url` and `codec` configuration keys have been removed. `auto_ask_capture_delay_seconds: 0` disables the delay; use `1.5` for the supplied half-duplex doorbell configuration, or `-1` to select the runtime default.

`log_level: debug` (default `info`) adds what is only of use when looking for a fault: per-stream audio levels of a plugin, what the wake word heard during an intercom call, the transcripts the wake word's checks read and what `kws.asr_fallback` made of each utterance that was not a wake word. At `info` no transcript of what was said near a node is logged, other than a command given to gocalis.

`state_file` (for instance `./state/gocalis.json`, on a volume that outlives the container) keeps what the `set` command changed across restarts. Left out, nothing is kept.

Speaker profile WAVs under `models.speaker_id.embeddings_dir` reload after a 500 ms trailing debounce, including atomic file replacement. Application configuration changes require a restart. `POST /api/reload-speakers` explicitly rereads the same profile directory.

HTTP `/api/ask` and `/ask` use the same fields as an `action: ask` command: `text`, `node_id`, `request_id`, `conversation_id`, `context_id`, `barge_in`, `require_speaker_id`, `vad_timeout_seconds`, `capture_delay_seconds`, `post_speech_silence_seconds`, `priority`, and `output_format`. The response's audio is the captured response, not the spoken prompt. Detached `/api/execute` commands return HTTP 202 after admission; invalid requests return 400 and overload/shutdown returns 503.

Each service admits at most 32 concurrent commands. Model and per-node queues hold at most 32 pending jobs/turns. Text is limited to 4,000 bytes; audio and capture to 120 seconds; HTTP and WebSocket command messages to 8 MiB. Each WebSocket server admits at most 64 clients with 32 queued outbound events per client and a five-second write deadline. Slow consumers are disconnected. Talkback buffers at most 100 encoded frames and discards pending playback on cancellation.

### Wake word: the engine

`kws.engine` is what listens on a node. `sherpa` (the default) is a general
English keyword spotter, told in `keywords_file` how the wake word sounds.
`livekit` is a network trained for one wake word
([comparison](docs/wake-word-engine.md), [training](tools/wakeword/README.md)):

```yaml
kws:
  enabled: true
  engine: livekit
  model: ./models/wake/ambrosio.onnx   # a standard LiveKit WakeWord 2 model
  keyword: AMBROSIO                    # its name in the events and in verify.phrases
  threshold: 0.5                       # the default; not on the scale of sherpa's
```

Each engine refuses the other's keys. Everything below works the same with both.
Nodes with the same `model` share one copy of it. `gocalis -channel wake-file -node-id <id> -audio-file x.wav`
tries a node's engine on a recording.

### Wake word: second opinion, one breath, VAD gain, the recognizer as a spotter

Five per-node options under `kws:`, after Home Assistant's Voice Support app
([details and measurements](docs/wake-word.md)):

- `verify.enabled: true` — the ASR model transcribes the 1.5 s before each
  detection and the 0.4 s after it (`pre_roll_seconds`, `post_roll_seconds`),
  and the detection stands only if the text holds the wake phrase (compared by
  sound, so "Ey, Ambrosio" or "ambrosio" count for "Hey Ambrosio"). A refusal
  raises `wake_rejected`. Any failure or timeout accepts the detection. Every
  entry of `verify.phrases` and `verify.confusables` must have a word to match:
  the configuration refuses `""`, punctuation alone or a lone silent letter.
- `one_breath: true` — "Hey Ambrosio, enciende la luz" without a pause: when
  speech carries on after the wake word, the turn skips the reply and passes on
  the command said after the wake phrase. Needs `auto_ask`. The `wake` event's
  `text` is then the command alone, while its `recording` (`auto_ask_record`)
  holds everything from the pre-roll on: the wake word and what came before it.
- `vad_gain: true` — the turn's VAD hears a quiet or distant speaker at the
  wake word's own level (up to x16, never raising the room's background above
  -55 dBFS). Off in the sample `config.yaml`: no measurable effect so far.
- `ignore_quieter_db: 12` — for a room with a television: speech more than this
  many dB below the wake word does not count as speech in the turn, which so
  ends when the speaker stops, not when the television does. `0` (the default)
  is off. The log says the wake word's level at each turn. A television as loud
  at the microphone as the speaker still keeps the turn open, and a small value
  ends it on a speaker who lowers their voice.

- `asr_fallback: {enabled: true}` — for a microphone the keyword spotter
  hears badly (a narrowband camera): every utterance the spotter did not fire
  on while the node is idle is transcribed, and a wake phrase in it
  (`verify.phrases`, so it needs `verify.enabled`) starts the turn. With a
  command in the same utterance the `wake` event carries it at once (also
  without `auto_ask`); with the wake phrase alone the turn replies and
  listens. `max_seconds`, `end_silence_seconds`, `pre_roll_seconds` and
  `min_speech_seconds` say how utterances are cut. It runs the recognizer on
  everything said near the node: enable it only where that is acceptable. The
  `wake` event's `detector` is then `recognizer`. With `wake_in_call` it also
  listens while the node is in an intercom call, to what the node says into
  the call (and, on a node that hears its own speaker, to what the others
  say): a command in the same utterance is taken at once, the node hearing
  the stop chime alone.

`tools/wakeeval` measures the first three on synthesized Spanish speech, and
[docs/roadmap.md](docs/roadmap.md) lists what comes next.

#### One wake word, one room

When several nodes hear one person say the wake word, one of them answers: the
one that heard it loudest. The others stay as they were, without a chime or an
event; the log says which node answered. There is nothing to configure. Detections up
to 1.5 s apart are taken for one wake word, in a call too, so two people who say
it in two rooms at that same moment get one answer. With a single node that has
its wake word on nothing changes; with more, a node without `verify` answers 0.3 s
later ([details](docs/wake-word.md#one-wake-word-one-room)).

Nor does gocalis wake itself: while it says something that holds the wake phrase
("Soy Ambrosio, ..."), in whatever room, and for 1.5 s after, detections raise
`wake_rejected` with `reason: own_voice`. This goes by the text, so it does not
cover a recording (`play`).

#### The wake word while the node speaks

`kws.wake_while_speaking: true` (off by default) has a node listen for its wake
word while it says a text. Saying it cuts that short, as the `stop` command does,
and the turn starts as on an idle node. It needs:

- `verify.enabled`: nothing is cut before the recognizer has heard the wake
  phrase. A check that fails or hears nothing, which on an idle node accepts the
  detection, cuts nothing.
- a node whose microphone does not carry what it plays: `echo_cancellation` under
  `audio` or `rtc_stream`, or a plugin's `echo_free`. Without it gocalis refuses
  the configuration, or, for a plugin's node, logs that the option is ignored.

Only the room that answers is cut: another one that is speaking goes on, as do the
other rooms of a broadcast. A recording (`play`), an alert, an `ask` (its prompt has `barge_in`) and an
intercom call are not cut, and neither is a text that holds the wake phrase. Where
another room can still be heard over the command, set `ignore_quieter_db`.

### Sound meter (lights that follow the music)

A node with `sound.enabled: true` has a sound meter (`internal/sound`): while it is
switched on it publishes a `sound` event every `interval_ms` (default 250) with what the
mic hears. It is switched with the `sound` command, for a while: `{"action": "sound",
"node_id": "camara-patio-trasero", "enabled": true, "seconds": 600}` (default 600, at most
4 h; sent again, it starts over; `enabled: false` switches it off). The answer is a
`sound_state` event with `enabled` and `seconds`. It is not a setting (`set`) and is not kept:
every node starts with its meter off (switch it on again on `node_ready`), and a
`sound_state` `enabled: false` says when its time ran out; `GET /api/nodes` has it too
(`sound`). A node connected on demand
(`autowake: false`) is held connected while its meter is on; if it cannot be connected the
answer is an `error` and a `sound_state` `enabled: false`.

```json
{"event": "sound", "node_id": "camara-patio-trasero",
 "sound": {"at": 1798142580750, "db": -31.2, "loud": 0.64, "bpm": 124.1, "beat_conf": 0.42,
           "beat_at": 1798142580510, "burst": false, "quiet_s": 0}}
```

`at` is when the interval's audio reached gocalis (unix ms: readings can arrive out of
order, drop the older), `db` the interval's level (dBFS) and `loud` the same between the last minute's quiet and
loud (0–1). `bpm` and `beat_conf` (0–1) come from an onset envelope (energy rises in three
bands every 10 ms) autocorrelated over 8 s; `beat_at` is when one beat reached gocalis (unix
ms): the next ones are `beat_at + k × 60000 / bpm`, and the audio reached gocalis late (about
a second from a camera), which whoever follows the beats allows for. `burst` marks a jump of
`burst_db` (default 9) over the median of the 3 s before (a drop, a cheer, applause; at most
one every 2 s); `quiet_s` counts the seconds below `quiet_db` (default -50 dBFS).
`interval_ms` is a multiple of 10 from 50 to 5000. After a gap in the audio (the stream
dropped) the meter starts over.

### `rtc_stream` nodes connected on demand

By default an `rtc_stream` node is connected from start to shutdown: Gocalis
holds the receive WebRTC connection and keeps the talkback backchannel warm,
reconnecting forever. A device whose link is fragile (a HomeKit doorbell, whose
session go2rtc keeps open for as long as anybody consumes its streams) can
instead be connected only while it is used:

```yaml
nodes:
  - node_id: front_door
    type: rtc_stream
    rtc_stream:
      api_url: http://go2rtc:1984
      stream_name: doorbell
      talkback_stream: doorbell_raw_homekit
      autowake: false            # default true: always connected
      idle_timeout_seconds: 30   # default 30
      ready_timeout_seconds: 20  # default 20
```

| Key | Default | Meaning |
|---|---|---|
| `autowake` | `true` | `false`: the node holds no connection while idle (no receive WebRTC connection, no WHIP talkback producer, no route POSTs, no reconnect loop), so go2rtc has no consumer of its streams. |
| `idle_timeout_seconds` | `30` | How long the node stays connected after the last `tts`, `play`, `ask` or intercom call on it ended. |
| `ready_timeout_seconds` | `20` | How long a request waits for the node to connect before it fails. |

Every turn on the node connects it first, whoever asks for it (WebSocket, MQTT,
HTTP, the dashboard, `gocalis-say`, an intercom page, a broadcast to `all`, a
wake turn): the node's audio must flow and the talkback route (posted once)
must be up before the turn starts. Requests that come together share one
connect. A node that cannot be connected in time fails the request with an
error that says so (`node 'front_door': connect on demand: ...`), and nothing
keeps retrying in the background. While a turn holds the node a lost connection
is reconnected as on an always-connected node; an intercom call holds it for as
long as the node is in the call. The idle timeout starts when the last turn
ends, and then everything is closed. A node's wake word only hears while the
node is connected. With `diagnostics.enabled`, the node's diagnostics show
`on_demand_state` (`idle`, `connecting`, `ready`, `stopping`) and
`on_demand_holds`.

Shutdown cancels commands, closes event connections, joins command/wake/capture/reload work, and only then closes inference engines. An engine waits for any active native call before deleting its model. The review and rationale are in [docs/architecture-performance-review.md](docs/architecture-performance-review.md).

### Intercom

An intercom call is a conference carried through Gocalis's nodes: participants
join and leave it while it runs, and each one hears all the others. A
participant is a node, or a remote: an app or an intercom page (a browser). A
bell chime tells the call that someone joined (rising) or left (falling), and
that the call is over.

| Request | Effect |
| --- | --- |
| `{"action": "intercom", "node_ids": ["living_room", "front_door"], "duration_seconds": 120}` | Puts the nodes in a call together. When none is in a call, a new one starts; when some already are in one, the others join it. A remote in a call may be listed too (`["maria", "living_room"]`): the nodes join its call. Optional, for a new call: `"wait": true` (it waits for somebody to answer; a single node will do), `"wait_seconds"` (how long it waits) and `"wait_tone": true` (a ring-back tone while it waits); see below. |
| `{"action": "intercom_extend", "node_id": "living_room", "duration_seconds": 300}` | The call the participant is in lasts at least that much more (0: the default). Answered with `intercom_extended`, whose `remaining_seconds` is the time it has left; a call with more left keeps it. |
| `{"action": "intercom_leave", "node_id": "living_room"}` | Takes one participant (node or remote) out of its call. The call goes on for the others. |
| `{"action": "intercom_stop", "node_id": "front_door"}` | Ends the whole call the participant is in. |

A running call ends when fewer than two participants remain (`reason: "left"`), on its
deadline (`"timeout"`), or when it is stopped (`"stopped"`). Nodes nobody is at
(cameras, a doorbell) are listed in `intercom.unattended`: in a call that
anybody else is or has been in they do not hear each other, only the others do
(in earshot of each other they would howl), and it ends (`"left"`) when only
they remain. A call between such nodes alone is like any other, and `"attended":
["yard"]` in the `intercom` request says somebody is at that one (they asked for
the call there): in this call it counts as any other node. The deadline is
`duration_seconds` (default `intercom.default_timeout_seconds`) after the last
join: every join pushes it back.

Events: `intercom_started`, `intercom_joined`, `intercom_left`,
`intercom_extended` and `intercom_ended`. All carry `call_id` (`call-1`, ...)
and `node_ids` and `remote_ids` (apps and pages, e.g. `maria` or `web-1`): who
is in the call after the event. Joined and left add
`participant_id` (who), ended adds `reason` and `duration_seconds`, the others
`remaining_seconds`. A node whose playback fails is dropped from the call
(`intercom_left` with `status: "error"`); the call ends in error only if that
leaves a single participant.

**Calls that wait.** A new call waits for an answer before it starts when the
request says `"wait": true`, or when one of its nodes is one somebody has to
answer and nobody is on it (see
[Nodes somebody has to answer](#nodes-somebody-has-to-answer)): that node is
rung. With `wait` the call may have a single node: the doorbell can wait alone
for somebody at home (`{"node_ids": ["front_door"], "wait": true}`), without
ringing Telegram. A call that waits is announced with `intercom_ringing`
(`ringing_ids` lists the nodes being rung, empty when it rings nobody), and
leaves its nodes alone meanwhile, free for any `tts`, `play` or `ask`. The
retained state shows it with `"ringing": true`.

The call starts (`intercom_started`) as soon as somebody answers it: a rung
node answering, or anybody else joining the call (another `intercom` request
naming a node of the call and a new one, an intercom page, or an app).
`participant_id` on that `intercom_started` says who started it, and a joiner
that starts the call gets no `intercom_joined` of its own. A node somebody is
already on (people already in the Telegram voice chat) answers at once: such a
call does not wait. The call's `duration_seconds` counts from the answer. A
rung node that has not answered by then keeps ringing, to join the running
call: `intercom_joined` when somebody answers, or `intercom_left` with
`reason: "unanswered"`, the call going on for the others. Events keep listing
a node still being rung in `node_ids`, and in `ringing_ids` until it answers
or leaves.

How long it waits:

- With `wait_seconds`, or with `wait` and no `wait_seconds`
  (`intercom.default_wait_seconds`, 60 when unset), the call waits until that
  deadline, and then ends with `reason: "unanswered"`, ringing nobody any more.
  A rung node that is not answered before the deadline (`intercom_left`,
  `"unanswered"`) does not end it: it goes on waiting while a node that is not
  rung is in it. A `wait_seconds` shorter than the ring ends the call, and the
  ring, at the deadline. While it waits, events carry
  `wait_remaining_seconds`.
- Without either (a call that waits only because it rings), it ends with
  `reason: "unanswered"` once nobody is left being rung.
- `wait_seconds` does nothing on a call that does not wait.

A call that waits also ends when its last node that is not rung leaves
(`"left"`), or with `intercom_stop` (`"stopped"`).

With `"wait_tone": true` the nodes of a call that waits, except those being
rung (so the doorbell), hear a ring-back tone: 425 Hz, 1.5 s on and 3 s off.
It stops the moment the call starts or ends, never plays in a running call,
and does nothing on a call that does not wait. It does not take the
nodes over: a `tts`, `play` or `ask` on them goes ahead of it at once (cutting
a tone short), and the tone carries on after it.

**Intercom page.** `GET /intercom` serves a standalone page meant to sit behind
a signing-in reverse proxy (it asks for the API token like the dashboard, or
takes `?token=`; `?node=front_door` preselects the node). The page joins the
call the node is in, or starts one with it, so several browsers can be on the
doorbell, and talk to each other, at once. "Hablar" joins with the microphone
open and "Escuchar" joins to listen only; once in the call the microphone can be
opened and closed at any time, and the browser only asks for it when it is first
opened. "Colgar" leaves, and the call goes on for the others. The page shows and
plays the node through a plain go2rtc viewer in an iframe (`intercom.viewers`,
e.g. `stream.html?src=doorbell_tv&mode=webrtc`): go2rtc fans that stream out and
Gocalis does not relay it. Everything else travels over
`GET /api/intercom/ws?node_id=...`: the browser microphone, while open, goes up
as 16 kHz mono PCM16 binary frames, and the rest of the call (the other pages
and nodes, the chimes) comes down in the same format, next to the call's events
as JSON. A node without a viewer is heard through that same downlink. Gocalis
pings each page and takes one that stops answering out of the call, whether or
not it was sending a microphone.

**Apps.** An app (the Flutter app, say) joins a call as a remote, exactly like
the page, and does not need to be a node: it never gets TTS or asks. It
controls calls through MQTT and carries its audio over WebRTC (or the page's
WebSocket):

1. It subscribes to `gocalis/status`, `gocalis/state/intercom` (retained: who
   is in which call now) and `gocalis/event/intercom_+`. Ringing the phone when
   the doorbell is pressed is up to the automation (a push notification from
   Home Assistant or Node-RED that opens the app).
2. It joins the call of a node, or starts one with it:
   `POST /api/intercom/rtc?node_id=front_door&plays_node=false` with its SDP
   offer (`Content-Type: application/sdp`, one Opus audio track, sendrecv,
   optionally a data channel, ICE gathering complete) and its token in
   `Authorization: Bearer`. The answer comes back with `201`, its participant
   id in `Gocalis-Remote-Id` and its session in `Location`.
   `plays_node=false` makes gocalis send the node's audio in the mix, so the
   app plays a single audio stream (show the go2rtc video muted); `true` leaves
   the node out of the mix, for an app that plays it from go2rtc itself.
3. It brings more devices into its call with
   `gocalis/cmd/intercom` `{"node_ids": ["maria", "living_room"]}` (or the
   data channel action below), and hangs up with `DELETE <Location>` (or
   `gocalis/cmd/intercom_leave` `{"node_id": "maria"}`); `intercom_stop` ends the
   call for everybody.
4. When its network changes, it sends a new offer with an ICE restart to
   `PATCH <Location>` and gets the answer; meanwhile it keeps its place in the
   call for `intercom.resume_seconds` (default 15). An app that does not
   connect within 15 s of its offer, or is not back within the resume window,
   leaves the call.

On the data channel, when the app opens one, it gets the events of its call
(the first, `intercom_state`, says where the call stands) and may send the
actions below. The WebSocket transport (`/api/intercom/ws`, PCM16 at 16 kHz,
see the page) takes the same actions and parameters (`plays_node`, `name`), and
its messages carry a `resume_token`: after a drop (no close frame), a socket
opened with `?resume=<resume_token>` within the resume window takes the place
back (`intercom_resumed`).

| Action (data channel or socket) | Effect |
| --- | --- |
| `{"action": "invite", "node_ids": ["living_room"]}` | Brings the nodes into the call. |
| `{"action": "extend", "duration_seconds": 600}` | The call lasts at least that long from now (`intercom_extended`, unless it already had more time left). |
| `{"action": "stop"}` | Ends the call for everybody. |
| `{"action": "leave"}` | Hangs up. |

`GET /api/intercom/calls` lists the calls like `gocalis/state/intercom`, and
`GET /api/intercom/config` the nodes the caller may use, their viewers, whether
WebRTC is available (`rtc`) and `resume_seconds`. An app's participant id is
its client name (see `security.clients`), or, with the shared token or no
authentication, the `name` it passes (`?name=maria`). A name still in use (an
earlier place of the same app whose connection dropped and is in its resume
window) gets a number (`maria-3`), so an app should use the id it is given
(`Gocalis-Remote-Id`, `remote_id`) in its commands. `intercom.ice_servers` sets the STUN/TURN servers of the
WebRTC transport (default: a public STUN server; `[]`: none, enough on a LAN
or VPN).

**Apps away from home (ICE-TCP).** An app that reaches the house only through
a tunnel that carries TCP (not UDP) cannot use the call's UDP media. With
`intercom.ice_tcp_port` set, gocalis also takes WebRTC media over TCP on that
one port, shared by every call (ICE-TCP, `tcptype passive` candidates next to
the UDP ones). Phones on the LAN keep using UDP, which ICE prefers; TCP is the
way in for the others, at the cost of a short stall when a packet is lost.
`intercom.ice_ips` limits the host candidates (UDP and TCP) to the given
addresses, instead of every address of the host, Docker bridges included, so
the app does not have to guess which one is the house's; with a single
address, the ICE-TCP port listens on that address only. The public address a
STUN server finds is still offered unless `ice_servers: []`. gocalis warns at
start about a listed address the host does not have.

```yaml
intercom:
  ice_tcp_port: 8556          # 8555 is go2rtc's
  ice_ips: ["192.168.50.10"]  # gocalis's LAN address
```

gocalis does not start when the port cannot be listened on. With host
networking the port opens on the host: allow it from the LAN and the VPN
subnet, and do not forward it on the router.

**One source of doorbell audio.** Every call plays through the node's normal
output: for the doorbell, the single WHIP producer on `talkback_in` and the one
`ffmpeg:talkback_in#audio=eld` bridge into `doorbell_raw_homekit` that TTS uses.
Nothing in the intercom opens another `?dst=` route or a browser backchannel;
go2rtc's `Stream.Play` stops every other bridge on that stream, so a second
sender would cut Gocalis off. Gocalis re-posts its bridge only when go2rtc no
longer lists it, and never within 12 seconds of posting it (go2rtc is still
starting it then).

**Priority.** A call takes its nodes over: the TTS, play or ask in progress is
cut off (an ask ends with status `error`, `"interrupted by an intercom call"`,
without running ASR). Until the node leaves the call, every TTS/play/ask for it,
including `gocalis-say` and the HTTP API, fails at once with
`"node is in an intercom call"` rather than being queued (a stale reply played
after the call would be worse). A broadcast to `all` skips it. A node is in one
call at a time.

**No self-hearing.** While a node is in a call its microphone reaches only the
call's mix, never wake word detection, VAD, ASR or the assistant, and the mix a
participant gets leaves its own microphone out. That holds for the node's
`auto_ask_capture_delay_seconds` after the call too, while the device plays out
its buffered tail.

**The assistant in a call.** Both rules above have an opt-in exception, so that
a call does not put a node out of the assistant's reach.

- `call_mode` on a `tts`, `play` or `ask` request says what to do when the node
  is in a call instead of failing. `"node"` runs it inside the call for that
  node alone: a TTS or recording is mixed into what the node hears, and an ask
  sets the node aside from the conversation (the others do not hear its
  microphone and it does not hear them) while it plays its prompt and listens,
  then puts it back. `"all"` (TTS and play) plays it for everyone in the call,
  pages included. The option does nothing for a node that is not in a call, and
  a broadcast to `all` nodes with it reaches the ones in a call individually.
  An ask in a call has no barge-in and no voice challenge; its result carries
  `in_call: true`. The dashboard's Say and Ask send `"node"` unless another
  choice is made there.
- `kws.wake_in_call: true` on a node keeps its wake word armed during a call.
  Saying it starts the node's usual wake turn inside the call, as an ask with
  `call_mode: "node"`: the node is set aside, hears the listening chime, says
  its command, and is back in the call while the command is transcribed (with
  `one_breath`, a command said straight after the wake word is listened on
  to, without the chime). The
  `wake` event then carries `in_call: true`, so a flow can tell "Ambrosio, cuelga"
  said in a call (and answer it with `intercom_stop` or `intercom_leave`) from
  an ordinary command. The others still hear the wake word itself, and the
  start of a command said in the same breath: the node is set aside once the
  wake word has been recognised.

  With `kws.asr_fallback` the recognizer listens for the wake word in the
  call too, as it does on the idle node.

  Enable it only on a node whose microphone does not pick up its own speaker
  (a speakerphone with hardware echo cancellation). On any other node, whoever
  is in the call can say the wake word through that node's speaker. Setting the
  node aside keeps them from dictating the command that follows, but a flow
  should still check `in_call` (and `speaker`, with speaker verification)
  before it does anything a visitor at the door must not trigger.

### Plugins

A plugin is an optional part of gocalis, compiled in and switched on in
`config.yaml`:

```yaml
plugins:
  - id: telegram          # how requests address it
    type: telegram_call   # the plugin code
    settings: {...}       # belong to the type
```

A plugin can add a **node**, whose id is the plugin's. `tts`, `play`, `ask`
and `intercom` reach it like a configured node, so flows use it with the
nodes they already have. Such a node is run like a configured one, on the
plugin's transport, and is set up the same way: the plugin's entry takes a
`node:` block with the keys every node has (`kws`, `diagnostics`). A `kws`
there (wake word, `verify`, `one_breath`, `wake_in_call`, ...) gives the node
a wake word: it listens to what the plugin's transport delivers, and its
`wake` events carry the plugin's id. What differs between transports is what
they declare, not how the node is run: a node somebody has to answer is rung
before each turn, and a transport whose microphone never carries its own
playback (a conference) is listened to while it speaks. The plugin can also
take commands of its own, and report with events that carry its id:

```json
{"action": "plugin", "plugin": "telegram", "command": "hangup"}
```

```json
{"event": "call_ringing", "plugin": "telegram", "node_id": "telegram", "data": {"chat": "Casa", "ring_seconds": 60, "started_voice_chat": true}}
```

`args` is an object with the command's own parameters, and an arg the plugin
does not know is refused. A command the plugin refuses is answered with an
`error` event that has `plugin` set. `GET /api/plugins` lists the plugins and
whether each is usable right now (`ready`, `detail`); the dashboard shows the
same. A plugin that needs a login has a setup step: `gocalis -config
config.yaml -plugin-setup <id>`.

A plugin type is a package under `internal/plugins` that registers itself with
`plugin.Register` and is linked in from `cmd/main.go`. It gets a way to add its
node and to emit events; see `internal/plugin`.

#### Nodes somebody has to answer

A speaker or a doorbell is always there: what is said to it plays at once. A
call is not: somebody has to pick up. `GET /api/nodes` tells the two apart
(`"answer": "auto"` or `"call"`), and every action does the right thing on
both, so a flow does not need to know which kind it talks to:

| Action on a node that has to be answered | What happens |
|---|---|
| `tts`, `play` | The node rings (`"call": "ringing"` in its state). Once somebody answers it plays; `tts_completed` / `play_completed` as usual. Nobody answering has `reason: "unanswered"`, somebody leaving midway `reason: "hung_up"`: on an `error` for a `tts`, on `play_completed` for a `play`. |
| `ask` | Rings, asks whoever answers and listens to them. `ask_completed` has `status: "unanswered"` when nobody did and `"hung_up"` when they left without an answer; an answer given before hanging up counts. |
| `intercom` | Rings that node and leaves the others alone: `intercom_ringing`, then `intercom_started` when somebody answers, or when anybody else joins the call first (then the node keeps ringing, to join it), with the call's time running from there. Nobody answering takes the node out (`intercom_left`, `reason: "unanswered"`), which ends a call nobody else joined (`intercom_ended`, `reason: "unanswered"`), unless the call waits with a deadline (`wait`, `wait_seconds`): then it waits on until the deadline. Hanging up takes the node out too (`intercom_left`, `reason: "hung_up"`). Joining a running call, the node is announced with `intercom_ringing` and `intercom_joined` once answered. |
| `tts` / `play` to `"all"` | Never rings anybody: a broadcast is for the nodes that are always there. |

Once somebody answered, what follows does not ring again while they are on the
line: an `ask`, then a `tts` with the reply, is one call.

#### `satellite`: a voice device on the network as a node

A microphone and a speaker in any room, with an ESP32 that connects to
gocalis over Wi-Fi. [`firmware/satellite`](firmware/satellite/README.md) is the
device's side, for the ReSpeaker Lite Voice Assistant Kit.

```yaml
plugins:
  - id: kitchen                      # the node's id
    type: satellite
    settings:
      listen: "192.168.1.10:9095"    # where the device connects: an address its network reaches
      token: "a-long-random-string"  # the same one in the device's firmware
      output_gain_db: -12            # volume of all that is played on it (default 0)
      echo_free: false               # its microphone never carries what it plays (default false)
    node:
      kws: {...}                     # as on any node
```

The device sends what its microphone hears all the time and plays what it
gets, so the wake word, the recognizer and the voices are gocalis's, as on every
node. The node is there while the device is connected (`node_ready`,
`node_gone`); `GET /api/plugins` says where it is connected from. One entry is
one device: a second one needs an entry with a port of its own.

The microphone is not listened to while gocalis speaks on the node, as on any
node that does not declare its echo cancelled. A device that does cancel it says
so with `echo_free: true`, which is what `barge_in` needs. The audio and the token go over
the network unencrypted: keep the port inside the home network.

For a device of another make, the protocol is a WebSocket opened with
`Authorization: Bearer <token>`, with binary messages of mono 16 kHz PCM16
(little endian) in both directions. The device has to send without pause: after
5 s without audio gocalis takes it for gone. It also gets text messages with
what to show on its light, one word each: `listening` (what is said now is
heard), `thinking` (the answer to a command is on its way), `refused` (that was
not taken for the wake word: a flash, nothing follows it) and `off`.

#### `remote_room`: a room another program keeps

A node somebody has to answer whose sound is another program's: gocalis tells it
when somebody is needed there and exchanges the sound with it, and knows nothing
of how they are called. `telecall`, which puts the node in a Telegram group's voice
chat with a camera on its screen, is one.

```yaml
plugins:
  - id: telegram                     # the node's id
    type: remote_room
    settings:
      listen: "127.0.0.1:9096"       # where the program connects
      token: "a-long-random-string"  # the program shows it
      echo_free: true                # what is heard there never carries what gocalis plays (default false)
    node:
      kws: {...}                     # as on any node
```

The node behaves as [any that has to be answered](#nodes-somebody-has-to-answer).
It is there all the time; while the program is not connected, using it fails with
an error that says so. `GET /api/plugins` tells whether it is. How long it rings
and when it hangs up is the program's affair. The protocol, a WebSocket with 20 ms
frames of mono 16 kHz PCM16 and a few JSON messages, is described in
[`remoteroom.go`](internal/plugins/remoteroom/remoteroom.go). The audio and the
token go unencrypted: keep the port on the machine or inside the home network.

#### `telegram_call`: a Telegram group as a node

The plugin makes the voice chat of a Telegram group a node that has to be
answered. Using the node opens the group's voice chat and gocalis waits in it;
the moment somebody of the group comes in, they are who the node reaches:

- **Answer the door from Telegram:** when the doorbell rings, the flow starts
  an intercom call between the doorbell and this node
  (`{"action": "intercom", "node_ids": ["front_door", "telegram"], "wait_tone": true}`).
  The doorbell is left alone (hearing the ring-back tone) until somebody
  answers; then the chime plays and the two sides talk. Somebody at home can
  answer instead by joining the call from another node (`{"action":
  "intercom", "node_ids": ["front_door", "living_room"]}`) or an intercom
  page: the group keeps ringing, to join the call when somebody comes in.
- **Say or ask something:** `{"action": "tts", "node_id": "telegram", "text":
  "..."}` and `{"action": "ask", "node_id": "telegram", "text": "..."}` ring
  the group and speak to, or ask, whoever comes in.

```yaml
plugins:
  - id: telegram          # the node's id
    type: telegram_call
    settings:
      api_id: 123456
      api_hash: "0123456789abcdef0123456789abcdef"
      phone: "+34600000000"
      session_file: "data/telegram.session"
      chat: "Casa"
      title: "Timbre"
      ring_seconds: 60
      idle_seconds: 15
      stay_while_occupied: true  # optional: stay while anybody is in the voice chat
      standby: true              # optional: join whoever goes into the voice chat
    node:                 # optional: the node's own settings, as on a configured node
      kws:                # the wake word, said in the voice chat
        enabled: true
        wake_in_call: true  # also during an intercom call (phones cancel their own echo)
        # ...models, keywords_file, verify, as on a configured node
      diagnostics:
        enabled: true
        recording_dir: ./recordings
```

With `node.kws`, whoever is in the voice chat with gocalis can use the wake word as
in a room: on its own, or in an intercom call with `wake_in_call` (for
instance to have a flow add another node to the call). It hears only while
gocalis is in the voice chat and somebody answered.

- **The account.** Only a Telegram *user* can be in a voice chat; a bot
  cannot. Give gocalis an account of its own: an account is in a voice chat
  once, so the one you answer with cannot also be gocalis. `api_id` and
  `api_hash` come from <https://my.telegram.org> ("API development tools").
- **The login** is done once: `gocalis -config config.yaml -plugin-setup
  telegram` asks for the code Telegram sends (and the two-step password, if
  the account has one) and writes `session_file`. In Docker, run it in the
  running container (`docker exec -it gocalis gocalis -config /app/config.yaml
  -plugin-setup telegram`); gocalis picks the login up without a restart.
  Whoever has that file has the account: keep it on a volume that outlives the
  container, and out of repositories and shared backups. Until there is a
  login the node exists and tells whoever uses it why it cannot be reached.
- **The group** (`chat`) is its `@username`, its numeric id, or its exact
  title: a group, not a person, because only groups have voice chats. The
  account must be a member, and to start the voice chat an admin that can
  manage video chats. Use a private group: everybody who can come into its
  voice chat can talk at your door. `-plugin-setup` checks `chat` and, when it
  is empty or does not name a group, lists the account's groups with their ids.
- **`ring_seconds`** (default 60, at most 240) is how long gocalis waits in
  the voice chat before what rang fails as unanswered.
- **`idle_seconds`** (default 15) is how long gocalis stays after a `tts`,
  `play` or `ask`, so that a reply does not ring again. An intercom call hangs
  up as soon as it is over.
- **`stay_while_occupied`** (default off): once answered, gocalis stays in
  the voice chat until everybody on Telegram has left, the voice chat is
  closed or `hangup` is sent: neither the end of a turn (`idle_seconds`) nor
  that of an intercom call (`intercom_stop`) takes it out. With `node.kws`
  whoever is there can go on giving commands, like in a room, and a flow can
  put the node in another intercom call without ringing again.
- **`standby`** (default off): whenever somebody of the group is in its voice
  chat, gocalis joins them by itself, without ringing: `call_answered` with
  `standby: true`. It looks every `standby_poll_seconds` (default 10), and at
  once when Telegram reports a change. Standby implies `stay_while_occupied`
  (gocalis leaving while people are there would only have it join them
  again). After `hangup` it leaves that voice chat alone until it has seen it
  empty, and after joins that fail it waits longer before the next one.

| Command | Meaning |
|---|---|
| `hangup` | Takes gocalis out of the voice chat at whatever point it is: ringing, or with somebody on the line. What was waiting or running on the node ends. |

| Event | Meaning |
|---|---|
| `call_ringing` | The voice chat is open and nobody is there yet. `data`: `chat`, `ring_seconds`, `started_voice_chat`. |
| `call_answered` | Somebody came in. `data`: `chat`, `answered` (their names). |
| `call_ended` | gocalis is out of the voice chat. `reason`: `unanswered` (nobody came in time), `hung_up` (everybody on Telegram left), `completed` (nothing more to do on the node: the intercom call is over, or `idle_seconds` passed), `closed` (the voice chat was closed from Telegram), `cancelled` (what rang was given up before anybody answered), `stopped` (`hangup`), `shutdown`, or `error` with `message`. `data`: `chat`, `answered` (whether anybody came in), `duration_seconds`, `standby` (standby joined; nobody was rung). |

These come on top of the node's own events (`node_state` with `"call": "ringing"`,
and the ones of whatever action used the node), and all carry `node_id` and
`plugin`, both the plugin's id.

At the end gocalis leaves the voice chat, and closes it if it was the one that
started it. A voice chat that was already going is used as it is: with people
in it the node is answered at once, and afterwards it is left open.

Telegram does not ring anybody for a voice chat: members see it at the top of
the group, with a notification according to their settings for that group. To
make it ring, have the flow also send a message to the group when it starts
(`call_ringing` is the moment).

### Local multi-device audio simulator

[tools/simulator](tools/simulator/README.md) provides virtual RTSP microphones and
speaker capture beside a pinned go2rtc instance, a localhost browser UI, YAML
scenarios, and container transport checks using Gocalis's real WebRTC client.
It supports bidirectional Opus and the existing WHIP → AAC-ELD doorbell route.

Doorbell capture/transport behavior, opt-in diagnostics, simulator faults, and
physical measurement steps are documented in
[Doorbell audio reliability](docs/doorbell-audio-reliability.md).
