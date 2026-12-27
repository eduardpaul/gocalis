# Satellite firmware

Turns a [ReSpeaker Lite Voice Assistant Kit](https://wiki.seeedstudio.com/xiao_respeaker/) (the one with the XIAO
ESP32S3 soldered on) into a node of gocalis. The board's XMOS chip cleans up what the two microphones hear and cancels
the echo of the speaker connected to the board; the ESP32 sends the result to gocalis over Wi-Fi and plays what comes
back. gocalis's side is the [`satellite` plugin](../../README.md#satellite-a-voice-device-on-the-network-as-a-node).

It is [ESPHome](https://esphome.io) (2026.12 or newer) with one component of our own, `components/gocalis_satellite`.

## Before the first time

The board has two USB-C ports. The one next to the 3.5 mm jack is the XMOS chip's, the one on the small board is the
ESP32's.

1. Connect the speaker to the board. Only what is played through the board is cancelled from its microphones.
2. **Leave the XMOS chip as it is.** The kit comes with the 16 kHz I2S firmware this needs. To see what it has,
   connect its port and run `sudo dfu-util -l`: product and version are in the answer. Boards have been left dead by
   an update of this chip ([report](https://github.com/formatBCE/Respeaker-ESPHome-integration/issues/94)), so change
   it only when gocalis's log says the device sends about 48000 samples a second. Fewer than 16000 is the network's
   doing, not this chip's. Nothing here writes to it.

## Build and flash

```bash
python3 -m venv venv && venv/bin/pip install esphome
cp secrets.example.yaml secrets.yaml      # and fill it in
venv/bin/esphome run respeaker-lite.yaml --device /dev/ttyACM0   # the ESP32's port
```

Later versions go over Wi-Fi: `esphome run respeaker-lite.yaml --device satellite.local`. A second device needs a name
of its own, given every time: `esphome -s name kitchen run ...`. Without it an update renames the device.

The compiled firmware contains the Wi-Fi password and the token. Do not share it.

## What to look for

- The device's log (`esphome logs respeaker-lite.yaml`): `Connected to gocalis`. `gocalis refuses the token` means the
  two tokens differ. `Audio lost in the last 10 s` means that the Wi-Fi held the audio
  back for longer than the device can keep it. The signal may be strong and the channel busy.
- gocalis's log: `[Plugin kitchen] The satellite connected from ...`, then the usual `[Node:kitchen]` lines.
  `The satellite at ... is gone: ... unexpected EOF`, and connected again some 2 s later, is the Wi-Fi having stood
  still for 2 s: try another place or channel.

## The light

| Light | Meaning |
|---|---|
| Blue | It hears you: from the wake word until you stop talking. Off for a moment while the chime sounds. |
| Amber, breathing | It heard a command and the answer is on its way (20 s at most). |
| A red flash | It heard something like the wake word, but the second check refused it. Say it again. |
| Off | Nothing is going on, or it is speaking. |

The colours are in `respeaker-lite.yaml` (`on_listening` and the ones after it). The mute button's red LED is another
one.

## Not there yet

The USR button and the volume are not used. The mute button works on its own: the XMOS chip silences the
microphones and lights the red LED, and gocalis then hears silence.
