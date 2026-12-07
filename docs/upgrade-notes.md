# Upgrade notes: the product review (branch `refactor/product-review`)

For whoever runs a gocalis instance built from `main` at `79550d5` (the 22
commits on top of `613201f`: `wake` command, `kws.asr_fallback`, talkback
codec and idle close, a plugin's wake word, Telegram standby) and the things
that talk to it: the automation that owns quiet hours, Node-RED flows, apps on
MQTT.

This version changes configuration keys and part of the API on purpose, with
no compatibility layer. **gocalis refuses to start on a `config.yaml` with the
old keys** (the error names the key), and **an old `wake` command over MQTT is
no longer heard at all**. Adapt the configuration and the clients in the same
deployment.

An instance still at `613201f` has none of the old keys or commands below:
for it, only sections 3 (new events and fields), 4 (logs) and 5 (what to
test) apply.

## 1. `config.yaml`

| Before | Now |
|---|---|
| plugin entry: `kws:` and `diagnostics:` beside `settings:` | the same blocks under `node:` on the plugin entry |
| `kws.asr_fallback: true` | `kws.asr_fallback: {enabled: true}` |
| `kws.asr_fallback_max_seconds: 6` | `kws.asr_fallback.max_seconds: 6` |
| utterances of `asr_fallback` ended by `kws.post_speech_silence_seconds` (0.7 when unset) | `kws.asr_fallback.end_silence_seconds` (default 0.7). If the node sets `post_speech_silence_seconds`, copy its value here to keep the cut where it was |
| (constants) 0.6 s kept before the onset, 0.3 s least speech | `kws.asr_fallback.pre_roll_seconds`, `min_speech_seconds`, same defaults |
| Telegram `standby: true` | unchanged, and still means staying while anybody is in the voice chat |
| (none) | Telegram `stay_while_occupied: true`: the same staying without standby's joining. `standby_poll_seconds` (default 10) |
| (none) | `state_file`, `log_level` (top level; see below) |

The Telegram plugin entry, before and after:

```yaml
# before                         # now
- id: telegram                   - id: telegram
  type: telegram_call              type: telegram_call
  settings: {...}                  settings: {...}
  kws: {...}                       node:
  diagnostics: {...}                 kws: {...}
                                     diagnostics: {...}
```

To do:

1. Move the plugin's `kws`/`diagnostics` under `node:`; turn `asr_fallback`
   into a block on the camera node.
2. Add `state_file: "./state/gocalis.json"` and mount a volume for it
   (`./state:/app/state`, already in the repository's `docker-compose.yaml`;
   the directory must be writable by the container). Without `state_file`
   nothing is kept across restarts, as before.
3. Add `log_level: debug` if you still read the lines listed in section 4.
4. Rebuild the image (the dashboard is built into it). A key gocalis does
   not know stops it at start with `Failed to load configuration: ... field
   <key> not found in type ...`, naming the line: fix the file until it
   starts.

## 2. The `wake` command is now `set`

| Before | Now |
|---|---|
| `gocalis/cmd/wake` `{"node_id": "x", "enabled": false}` | `gocalis/cmd/set` `{"node_id": "x", "settings": {"wake": false}}` (`node_id: "all"` as before) |
| event `wake_state` `{"node_id", "enabled"}` as the answer | event `settings_changed` `{"node_id", "settings": {"wake": false}}` |
| event `wake_state` (`enabled: true`) when a node with a wake word came up | event `node_ready` `{"node_id", "settings": {...}}`, for every node; `node_gone` when it is no longer up |
| retained `gocalis/state/wake` `{"living_room": true, ...}` | retained `gocalis/state/node/<id>` `{"node_id", "ready", "settings": {"wake": true}}`, one per node, removed when gocalis closes |
| `GET /api/nodes`: `"wake": true` | `"settings": {"wake": true}` |
| a command sent before the node was up: refused (`unknown node`) | taken, and applied when the node comes up |
| lost at restart: the automation resent it on `wake_state` | kept by node id; across restarts with `state_file` |

To do:

1. **The automation (nodematron's gocalis service):** publish `cmd/set` with
   `settings.wake`; read `event/settings_changed` and `state/node/<id>` in
   place of `event/wake_state` and `state/wake`. An old `cmd/wake` gets no
   answer over MQTT (gocalis does not subscribe to it), and an `error`
   (`unknown action: wake`) over WebSocket and HTTP.
2. **Resending on node start is no longer needed.** It does no harm; if you
   keep it, trigger it on `node_ready`. With `state_file`, mind the other
   direction: a wake word switched off stays off through a restart until
   something sends `wake: true`.
3. **Broker:** remove the retained message the old version left behind, once:
   `mosquitto_pub -r -n -t gocalis/state/wake`. Add `gocalis/cmd/set` to the
   ACL of whoever switches the wake word; `gocalis/state/#` already covers the
   new state topics.
4. **Node-RED:** update `node-red-contrib-gocalis` to 1.1.0 (new node
   `gocalis set`; the wake node passes `detector`) and restart Node-RED. Flows
   that built the `wake` command by hand must build `set`.

## 3. New in events (nothing to change unless a flow is strict about fields)

- `wake` and `wake_rejected` carry `detector`: `spotter` or `recognizer`
  (`asr_fallback`).
- Without `auto_ask`, a `wake` raised by `asr_fallback` now carries the command
  heard in the same utterance in `text` (it used to be dropped).
- `node_ready` / `node_gone` are raised for every node, at start, at shutdown
  and whenever a plugin's node comes or goes. A flow that forwards every
  event will see them.
- Telegram `call_answered` / `call_ended` are unchanged.

## 4. Logs

At the default `log_level: info` these lines are no longer printed; set
`log_level: debug` to have them back:

- Telegram: `hearing SSRC ...`, `... frames, peak so far ...`, `SSRC ... ended:
  ... packets ...`.
- `In the call the wake word heard ...` (the tally after an intercom call).
- `ASR wake: no wake phrase in ...` (one per utterance that was not a wake).
- The transcripts: `Wake check heard "..."` and `ASR wake heard "..."`.

Lines whose text changed (for anything that greps the log):

- `Wake check: <reason> (heard "...", "<phrase>" 0.92, ...)` is now
  `Wake check: <reason> ("<phrase>" 0.92, ...)`; the transcript is the debug
  line above.
- `[WAKE WORD DETECTED] Match found: 'X'!` is now `... 'X' by the spotter` (or
  `by the recognizer`).
- `ASR wake: "<text>" matched "<phrase>" 0.92 (...)` is now `ASR wake: matched
  "<phrase>" 0.92 in 2.1 s (...)`.
- A plugin's node logs `Registered (<type>) on its owner's transport` where it
  logged `Wake word on the plugin's audio` or `Registered (<type>)`.

## 5. What to test on the instance

The unit tests pass, but the tests that need the models and a speech corpus
were skipped where this was built, and no real device was attached. What
changed underneath, and what to check for each:

**a. Run the model tests** on a machine that has the models and a corpus from
`tools/wakeeval gen`:

```
GOCALIS_WAKE_MODELS=<models dir> GOCALIS_WAKE_CORPUS=<corpus dir> \
  go test ./internal/runtime -run 'Wake|Plugin' -v
```

**b. The Telegram node now runs on the same runtime as every other node**
(it had its own lighter path, and a third one when it had a wake word). It
declares that it does not hear itself, which is what keeps it full duplex.

- Ring, answer, `tts` and `ask` on `telegram`: the answer is heard and
  transcribed.
- Doorbell to Telegram intercom: both sides hear each other; ending it.
- The wake word in the voice chat, alone and with a command in one breath;
  the same during an intercom call (`wake_in_call`).
- Speak while gocalis is still speaking in the voice chat, and right after an
  intercom call ends: both must still be heard (no half-duplex mute, no guard
  after the call).
- Standby: joins when somebody enters, stays after a turn and after an
  intercom call, leaves when everybody has, respects `hangup`.

**c. The camera node (`asr_fallback`, `pcma`, `talkback_idle_seconds`).**

- The wake phrase alone: reply, chime, listening. The wake phrase with a
  command: stop chime only, and the `wake` event has the command and
  `detector: recognizer`.
- The cut of utterances feels as before (see `end_silence_seconds` above).
- The backchannel still closes after the idle time (the `pcm_alaw` sender's
  bytes stop growing) and the first sound after a close is whole.

**d. The doorbell (HomeKit, always-open talkback).** The go2rtc calls moved to
their own package without a change of behaviour; confirm the wake reply is
whole, and that after a go2rtc restart the talkback comes back by itself.

**e. A node without a wake word**, if there is one: its voice activity
detector now runs only while a turn listens to it. An `ask` on it over the API
must still hear the answer, including with `barge_in`.

**f. `set`.**

- `wake: false` on a node: saying the wake word does nothing; `wake: true`
  brings it back. `node_id: "all"`.
- Restart gocalis and send `set` as soon as `gocalis/status` is `online`: it
  is taken (no `unknown node`), and `state/node/<id>` shows it with
  `ready: false`, then `true`.
- With `state_file`: switch a wake word off, restart, and it is still off;
  `./state/gocalis.json` holds it. Switch it on and the file holds nothing
  for the node.
- The dashboard's node cards show and switch the wake word.

**g. Quiet hours end to end**, with the automation on the new command: the
schedule switches the wake word, and the camera's person-triggered switching
still follows.

## 6. The sound meter (`feat/sound-meter`)

New, nothing to adapt: a node with `sound.enabled: true` takes the `sound`
command (`gocalis/cmd/sound`, `{"node_id", "enabled", "seconds"}`), answered by
`sound_state`, and publishes `gocalis/event/sound` readings while it is on
(README, "Sound meter"). The meter starts off with every node: whoever had it
on switches it on again on `node_ready`. `sound_state` `enabled: false` also
says when its time ran out. Each reading has `at` (unix ms).
