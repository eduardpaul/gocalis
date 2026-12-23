"""Shared audio code: how a clip becomes what a gocalis node hears, and openWakeWord's features."""
import io
import os
from collections import deque
from pathlib import Path

import numpy as np
import soundfile as sf
import soxr
from scipy.signal import butter, fftconvolve, sosfilt

RATE = 16000
STEP = 1280           # openWakeWord scores every 80 ms
WINDOW = 32000        # 2 s: the 16 embeddings the classifier sees
HOME = Path(os.environ.get("WAKEWORD_HOME", Path.home() / "wakeword-training"))
DATA = HOME / "data"


def load(path_or_bytes):
    src = io.BytesIO(path_or_bytes) if isinstance(path_or_bytes, bytes) else str(path_or_bytes)
    x, sr = sf.read(src, dtype="float32", always_2d=True)
    x = x.mean(axis=1)
    return x if sr == RATE else soxr.resample(x, sr, RATE).astype(np.float32)


def pieces(path, minutes=10):
    """A recording of any length, some minutes at a time: a night of it does not fit in memory."""
    with sf.SoundFile(path) as f:
        while len(x := f.read(minutes * 60 * f.samplerate, dtype="float32", always_2d=True)):
            x = x.mean(axis=1)
            yield x if f.samplerate == RATE else soxr.resample(x, f.samplerate, RATE).astype(np.float32)


def in_turn(pool, fn, items, ahead=16):
    """pool.map, but reading only a few items ahead of the work: map reads them all, hours of audio, at once."""
    held = deque()
    for x in items:
        held.append(pool.submit(fn, x))
        if len(held) == ahead:
            yield held.popleft().result()
    while held:
        yield held.popleft().result()


LEAD = int(0.3 * RATE)


def trim(x, db=-40.0):
    """Cut the silence around the speech, so where the word ends is known; it starts LEAD samples in.

    The lead keeps the voice's soft onset. Cut 20 ms before the speech, sherpa's spotter hears 1 of 10
    "Ambrosio"s; with 200 ms or more, 10 of 10. A comparison without it is unfair to it.
    """
    n = 160
    frames = np.sqrt(np.mean(x[: len(x) // n * n].reshape(-1, n) ** 2, axis=1) + 1e-12)
    loud = np.flatnonzero(frames > frames.max() * 10 ** (db / 20))
    if not len(loud):
        return x
    a = loud[0] * n
    return np.concatenate([np.zeros(max(0, LEAD - a), x.dtype), x[max(0, a - LEAD): (loud[-1] + 1) * n + n]])


def following(x, gap):
    """A trimmed clip as said `gap` seconds after another (at most 0.3), without the rest of its lead."""
    return x[LEAD - int(gap * RATE):]


def level(x):
    return float(np.sqrt(np.mean(x**2) + 1e-12))


_band = butter(6, [200, 3400], btype="band", fs=8000, output="sos")


def camera(x):
    """A Tapo camera's microphone: 8 kHz G.711 A-law, back at 16 kHz."""
    y = sosfilt(_band, soxr.resample(x, RATE, 8000))
    a, s = 87.6, np.clip(y, -1, 1)
    m = np.abs(s)
    c = np.where(m < 1 / a, a * m, 1 + np.log(np.maximum(a * m, 1e-9))) / (1 + np.log(a))
    c = np.round(c * 127) / 127
    d = np.where(c < 1 / (1 + np.log(a)), c * (1 + np.log(a)) / a, np.exp(c * (1 + np.log(a)) - 1) / a)
    out = soxr.resample(np.sign(s) * d, 8000, RATE).astype(np.float32)
    return np.pad(out, (0, max(0, len(x) - len(out))))[: len(x)]


class Room:
    """Room responses and background noise, drawn at random."""

    def __init__(self, rng):
        self.rng = rng
        self.rirs = sorted((DATA / "rirs").glob("*.wav"))
        self.noise = sorted((DATA / "noise").glob("*.wav"))
        if not self.rirs or not self.noise:
            raise SystemExit("no rooms or noise in %s: run setup.sh first" % DATA)

    def reverb(self, x):
        h = load(self.rng.choice(self.rirs))
        k = int(np.argmax(np.abs(h)))
        y = fftconvolve(x, h[k:])[: len(x)]
        return (y * level(x) / max(level(y), 1e-9)).astype(np.float32)

    def background(self, n):
        x = load(self.rng.choice(self.noise))
        if len(x) < n:
            x = np.tile(x, n // max(len(x), 1) + 1)
        i = self.rng.integers(0, len(x) - n + 1)
        return x[i: i + n]

    def hear(self, x, speech, snr=(-3, 25), p_camera=0.4, p_reverb=0.6):
        """What a node hears of x, whose speech has the level `speech`."""
        r = self.rng
        if r.random() < p_reverb:
            x = self.reverb(x)
        b = self.background(len(x))
        x = x + b * speech / max(level(b), 1e-6) / 10 ** (r.uniform(*snr) / 20)
        x = x * 10 ** (r.uniform(-32, -8) / 20) / max(np.abs(x).max(), 1e-6)
        if r.random() < p_camera:
            x = camera(x)
        return np.clip(x, -1, 1).astype(np.float32)


def place(x, end, before=None, after=None):
    """x in a 2 s window ending `end` samples before the window does, with speech around it."""
    out = np.zeros(WINDOW + len(x), np.float32)
    stop = len(out) - end
    out[stop - len(x): stop] = x
    if after is not None:
        out[stop:] = after[:end] if len(after) >= end else np.pad(after, (0, end - len(after)))
    if before is not None:
        gap = 1600
        room = stop - len(x) - gap
        k = min(len(before), room)
        if k > 0:
            out[room - k: room] = before[-k:]
    return out[-WINDOW:]


def spanish(split, hours, name):
    """Read Spanish speech (Multilingual LibriSpeech), without what says the wake word `name`, or all but its ending."""
    import pyarrow.parquet as pq
    left = hours * 3600
    for name in split:
        for b in pq.ParquetFile(DATA / "speech-es" / f"{name}.parquet").iter_batches(batch_size=32):
            for r in b.to_pylist():
                if left <= 0:
                    return
                if name[:-1] not in r["transcript"].lower():
                    left -= r["audio_duration"]
                    yield load(r["audio"]["bytes"])


def pcm16(x):
    return (np.clip(x, -1, 1) * 32767).astype(np.int16)


class Features:
    """openWakeWord's frozen front end: melspectrogram, then Google's speech embedding."""

    def __init__(self, threads=1):
        import onnxruntime as ort
        o = ort.SessionOptions()
        o.intra_op_num_threads = o.inter_op_num_threads = threads
        o.log_severity_level = 3
        def open_(n):
            return ort.InferenceSession(str(DATA / "oww-base" / n), o, providers=["CPUExecutionProvider"])
        self.mel, self.emb = open_("melspectrogram.onnx"), open_("embedding_model.onnx")

    def _mel(self, pcm):
        return self.mel.run(None, {"input": pcm.astype(np.float32)[None]})[0].reshape(-1, 32) / 10 + 2

    def _embed(self, mel):
        w = np.stack([mel[i: i + 76] for i in range(0, len(mel) - 75, 8)])[..., None].astype(np.float32)
        return np.concatenate([self.emb.run(None, {"input_1": w[i: i + 64]})[0].reshape(-1, 96) for i in range(0, len(w), 64)])

    def window(self, x):
        """One 2 s window -> (16, 96), computed as the published negative features were."""
        return self._embed(self._mel(pcm16(x)))

    def stream(self, x):
        """Long audio -> one embedding per 80 ms, computed as a live stream is (and as gocalis does)."""
        pcm = np.concatenate([np.zeros(480, np.int16), pcm16(x)])
        mel = [np.ones((68, 32), np.float32)]
        mel += [self._mel(pcm[i: i + STEP + 480]) for i in range(0, len(pcm) - STEP - 479, STEP)]
        return self._embed(np.concatenate(mel))
