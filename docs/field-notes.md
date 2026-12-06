# Field notes

Measurements and observations from one installation (a Spanish-speaking home:
a USB speakerphone, a HomeKit doorbell, a TP-Link Tapo C320WS camera in the
back yard, a Telegram group). They are the evidence some features were built
on. They are not defaults, and another house, language or device will measure
differently: repeat them with `tools/wakeeval` and the diagnostics recordings
before relying on them.

## The recognizer as a second spotter (`kws.asr_fallback`), 2026-12-05

The camera gives 8 kHz G.711. The English keyword spotter fired on 3 of some
10 "Ambrosio"s said to it; gain only made it worse and its threshold changed
nothing (it never came close on the others). The recognizer (NeMo
FastConformer, Spanish) wrote "Ambrosio" in 7 of the 8 utterances.

On the same recording, the whole node (VAD, spotter, recognizer): 1 wake turn
with the spotter alone, 5 with `asr_fallback` (of 7 possible; the first
utterance held two). The rest were not cut: Silero did not call that quiet
narrowband speech speech. A fixed x6 gain on the idle VAD's copy made it 6;
that gain is not in the code. Each transcription took 0.15-0.26 s.

## The camera's speaker

### The backchannel only while something plays (`talkback_idle_seconds`)

The camera made an electronic noise after a reply, as if the stream were still
open, and it was: the node is always connected so that its wake word can
listen, and gocalis kept the microphone and the backchannel up together. While
connected, the talkback is fed 50 Opus silence frames a second; go2rtc turns
them into a constant PCMA stream to the camera (about 8 kB/s), so its speaker
never closes. This went on with the wake word off too.

What gocalis sends between turns is digital silence (peak 2 of 32768), so the
noise is the camera's speaker being open, not the audio. Hence
`rtc_stream.talkback_idle_seconds`: the backchannel (the WHIP producer and its
go2rtc route) is opened by a play, which waits for go2rtc to attach the
camera's backchannel before it sends audio, and closed that many seconds after
the last sound. The cost is the route's set-up before the first sound after a
close (the stop chime, often). The HomeKit doorbell keeps its continuous feed
(0, the default), which its AAC-ELD bridge needs.

To check it: the camera's talk stream in go2rtc has a `tapo` consumer with a
`pcm_alaw` sender; its `bytes` must stop growing between turns. Do not read
that stream over RTSP to hear what goes out: go2rtc opens its `tapo://` source
for the reader, a second camera session that carries the camera's microphone.
What gocalis sends is on the talkback-in stream.

### A voice for an 8 kHz speaker (not built; see the roadmap)

The replies sound low and poor on the camera:

- The Supertonic TTS comes out quiet: about -24 LUFS, peaks at -8 dBFS, with
  the node's `output_gain_db` at 0.
- Most of its energy is below 250 Hz (mean -25 dB there, -34 dB in
  400-2100 Hz).

Tried offline on a cached reply, down to the camera's PCMA: high-pass 300 Hz
(4 poles), +4 dB at 2.5 kHz (Q 1), compressor (-24 dB, 4:1, 5/80 ms, +6 dB),
+12 dB, limiter at -1 dBFS. The speech band (300-3400 Hz) went from -31.1 to
-17.7 dB mean, loudness from -24 to -16 LUFS, peaks -0.9 dBFS, no clipping.
The ffmpeg chain:

```
highpass=f=300:poles=2,highpass=f=300:poles=2,equalizer=f=2500:t=q:w=1:g=4,
acompressor=threshold=-24dB:ratio=4:attack=5:release=80:makeup=6dB,
volume=12dB,alimiter=limit=0.89:attack=2:release=50:level=false
```

Both versions of the same 3.3 s reply were played on the camera for a first
listen. Still to do, by ear at the camera: whether the processed one is
better, too quiet or harsh, and the amounts (gain, the high-pass, the presence
boost). The camera's own speaker volume (its app) adds to all of this.
