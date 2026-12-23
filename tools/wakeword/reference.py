"""Write <model>.wav and <model>.scores.json beside a LiveKit model: what gocalis's detector has to reproduce
(internal/ai, TestLivekitScoresArePythons). The audio is some of the test clips beside the model, in a room."""
import json
import sys
from pathlib import Path

import numpy as np
import soundfile as sf

from audio import RATE, STEP, Room, level, load, pcm16
from evaluate import LiveKit

model = Path(sys.argv[1])
clips = [load(p) for k in ("positive", "negative") for p in sorted((model.parent / "clips" / f"{k}_test").glob("*.wav"))[:6]]
x = np.concatenate([np.concatenate([c, np.zeros(RATE // 2, np.float32)]) for c in clips])
x = Room(np.random.default_rng(1)).hear(x, level(clips[0]), snr=(15, 15), p_camera=0)
x = pcm16(x[: len(x) // STEP * STEP])
sf.write(model.with_suffix(".wav"), x, RATE, subtype="PCM_16")
model.with_suffix(".scores.json").write_text(json.dumps(LiveKit(model)(x.astype(np.float32) / 32768).tolist()))
print(f"{len(x) / RATE:.0f} s")
