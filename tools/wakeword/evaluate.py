"""Measure wake word models, and sherpa's spotter beside them, on speakers they were not trained on.

Recall in a room and through a camera's 8 kHz microphone, near misses that fire, and false alarms per
hour of read Spanish speech and of what a home hears (AudioSet: music, television, chores). A model is
openWakeWord's classifier or LiveKit's standard or micro network; which one shows in its inputs. A
threshold means something else in each, so they are compared at the same false alarms per hour.
Recordings in <name>/household/test/{positive,negative} are measured apart:
those are the numbers to choose the threshold by.
"""
import argparse
import os
from concurrent.futures import ProcessPoolExecutor
from pathlib import Path

import numpy as np
import onnxruntime as ort
import yaml

from audio import DATA, HOME, RATE, STEP, Features, Room, following, in_turn, level, load, pieces, spanish

REPO = Path(os.environ.get("GOCALIS_DIR", Path(__file__).resolve().parents[2]))
KWS = REPO / "models/sherpa-onnx-kws-zipformer-gigaspeech-3.3M-2024-01-01"
_w = {}


def session(path):
    o = ort.SessionOptions()
    o.intra_op_num_threads = 1
    o.log_severity_level = 3
    return ort.InferenceSession(str(path), o, providers=["CPUExecutionProvider"])


class OpenWakeWord:
    def __init__(self, path):
        self.f, self.s = Features(), session(path)
        self.name = self.s.get_inputs()[0].name

    def __call__(self, x):
        f = np.concatenate([np.zeros((15, 96), np.float32), self.f.stream(x)])
        return np.array([self.s.run(None, {self.name: f[None, i: i + 16]})[0].item() for i in range(len(f) - 15)])


class LiveKit:
    """One step per 80 ms, its state carried along; it starts from two seconds of silence."""

    def __init__(self, path):
        self.s = session(path)
        self.outs = [o.name.removesuffix("_out") for o in self.s.get_outputs()[1:]]
        self.zero = {i.name: np.zeros(i.shape, np.int64 if "int64" in i.type else np.float32) for i in self.s.get_inputs()}
        self.input = "chunk" if "chunk" in self.zero else "mel"
        del self.zero[self.input]
        if self.input == "mel":   # the micro network leaves the log-mel to its host
            import json
            import librosa
            meta = self.s.get_modelmeta().custom_metadata_map
            self.params = next(json.loads(v) for k, v in meta.items() if "mel" in k)
            self.fb = librosa.filters.mel(sr=RATE, n_fft=512, n_mels=40, fmin=40, fmax=7600).T.astype(np.float32)
            self.win = np.concatenate([np.zeros(112), np.hanning(402)[1:-1]]).astype(np.float32)

    def steps(self, x):
        x = x[: len(x) // STEP * STEP]
        if self.input == "chunk":
            return x.reshape(-1, 1, STEP).astype(np.float32)
        f = np.lib.stride_tricks.sliding_window_view(np.concatenate([np.zeros(352, np.float32), x]), 512)[::160]
        out = []
        for i in range(0, len(f), 4096):
            z = np.fft.rfft(f[i: i + 4096] * self.win, axis=1)
            floor, offset, scale = self.params
            out.append((np.log((z.real ** 2 + z.imag ** 2) @ self.fb + floor) + offset) / scale)
        return np.concatenate(out).reshape(-1, 1, 8, 40).astype(np.float32)

    def __call__(self, x):
        state, out = dict(self.zero), []
        for c in self.steps(np.concatenate([np.zeros(25 * STEP, np.float32), x])):
            r = self.s.run(None, {self.input: c, **state})
            state = dict(zip(self.outs, r[1:]))
            out.append(r[0].item())
        return np.array(out[25:])


def _init(models):
    import sherpa_onnx as so
    _w["models"] = [(OpenWakeWord if not {"chunk", "mel"} & {i.name for i in session(m).get_inputs()} else LiveKit)(m) for m in models]
    part = lambda n: str(KWS / f"{n}-epoch-12-avg-2-chunk-16-left-64.int8.onnx")
    _w["kws"] = so.KeywordSpotter(tokens=str(KWS / "tokens.txt"), encoder=part("encoder"), decoder=part("decoder"), joiner=part("joiner"),
                                  keywords_file=str(REPO / "keywords.txt"), keywords_threshold=0.25, num_threads=1)


def scores(x):
    """Each model's score per 80 ms."""
    return [m(x) for m in _w["models"]]


def spotter(x):
    """When sherpa's spotter fires, in seconds."""
    k, at = _w["kws"], []
    s = k.create_stream()
    x = np.concatenate([x, np.zeros(RATE // 2, np.float32)])
    for i in range(0, len(x) - 319, 320):
        s.accept_waveform(RATE, x[i: i + 320])
        while k.is_ready(s):
            k.decode_stream(s)
            if k.get_result(s):
                at.append(i / RATE)
                k.reset_stream(s)
    return at


def clip(args):
    """A clip said in a room, a second and a half in; half the time a command follows at once."""
    path, cond, follow, seed = args
    rng = np.random.default_rng(seed)
    x = load(path)
    s = np.concatenate([np.zeros(int(1.5 * RATE), np.float32), x, following(load(follow), 0.1) if follow else np.zeros(0, np.float32), np.zeros(RATE, np.float32)])
    s = Room(rng).hear(s, level(x), snr=(3, 20), p_camera=float(cond == "camera"))
    a, end = 1.5, 1.5 + len(x) / RATE
    sc = [m[int(a / 0.08): int((end + 0.8) / 0.08) + 1] for m in scores(s)]
    at = [t for t in spotter(s) if a <= t <= end + 0.8]
    # Beside the scores, when each step ends, from the end of the word: kws.one_breath looks for a command after that.
    return cond, sc, (int(a / 0.08) + 1) * 0.08 - end, at[0] - end if at else None


def long(args):
    x, seed = args
    if seed is not None:
        x = Room(np.random.default_rng(seed)).hear(x, level(x), snr=(5, 25), p_camera=0.5)
    return len(x) / RATE / 3600, scores(x), len(spotter(x))


def home_sounds():
    """A minute at a time of AudioSet's evaluation clips, which no training here uses."""
    import pyarrow.parquet as pq
    held = []
    for f in sorted((DATA / "home").glob("*.parquet")):
        for b in pq.ParquetFile(f).iter_batches(batch_size=16):
            for r in b.to_pylist():
                held.append(load(r["audio"]["bytes"]))
                if len(held) == 6:
                    yield np.concatenate(held)
                    held = []


HOLD = 25   # one detection per two seconds


def alarms(sc, th):
    n, last = 0, -HOLD
    for i in np.flatnonzero(sc >= th):
        if i - last >= HOLD:
            n, last = n + 1, i
    return n


def threshold(streams, hours, rate):
    """The lowest threshold with at most `rate` detections per hour."""
    peaks = np.unique(np.concatenate([[s[i: i + HOLD].max() for i in range(0, len(s), HOLD)] for s in streams]))
    lo, hi = 0, len(peaks)          # peaks[hi:] are few enough; past the last one nothing fires
    while lo < hi:
        mid = (lo + hi) // 2
        if sum(alarms(s, peaks[mid]) for s in streams) <= rate * hours:
            hi = mid
        else:
            lo = mid + 1
    return peaks[lo] if lo < len(peaks) else np.nextafter(peaks[-1], 2)


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--config", default=os.path.join(os.path.dirname(__file__), "ambrosio.yaml"))
    p.add_argument("--size", default="pilot")
    p.add_argument("--model", nargs="+", help="models to compare (default: the one trained at --size)")
    p.add_argument("--rates", type=float, nargs="+", default=[1, 0.5, 0.2], help="false alarms per hour to compare at")
    p.add_argument("--workers", type=int, default=2)
    a = p.parse_args()
    cfg = yaml.safe_load(open(a.config))
    home, size = HOME / cfg["name"], cfg["sizes"][a.size]
    models = a.model or [str(home / f"{cfg['name']}-{a.size}.onnx")]
    neg = sorted((home / "clips/negative_test").glob("*.wav"))
    clips, quiet = {}, {}
    with ProcessPoolExecutor(a.workers, initializer=_init, initargs=(models,)) as pool:
        for kind in ("positive", "negative"):
            jobs = [(q, c, neg[i % len(neg)] if i % 2 and kind == "positive" else None, [i, c == "camera"]) for c in ("room", "camera")
                    for i, q in enumerate(sorted((home / f"clips/{kind}_test").glob("*.wav")))]
            clips[kind] = list(pool.map(clip, jobs, chunksize=4))
        quiet["speech"] = list(in_turn(pool, long, ((x, i) for i, x in enumerate(spanish(["test"], size["eval_hours"], cfg["name"])))))
        quiet["home"] = list(in_turn(pool, long, ((x, None) for x in home_sounds())))
        house = home / "household/test"
        if real := sorted((house / "positive").glob("*.wav")):
            # They end with the word, and a network needs to hear a little more: a live node always does.
            quiet["household positive"] = list(in_turn(pool, long, ((np.pad(load(q), (0, RATE // 2)), None) for q in real)))
        if real := sorted((house / "negative").glob("*.wav")):
            quiet["household negative"] = list(in_turn(pool, long, ((x, None) for q in real for x in pieces(q))))
    recorded = quiet.pop("household positive", None)
    hours = {k: sum(r[0] for r in v) for k, v in quiet.items() if v}
    names = [f"{k}, {c}" for k in ("heard %", "near misses %") for c in ("room", "camera")] + [f"alarms/h {k} ({h:.1f} h)" for k, h in hours.items()]
    names += ["household heard %"] if recorded else []
    print("| | threshold | " + " | ".join(names) + " |\n|---|---|" + "---|" * len(names))

    def row(name, th, fired, count):
        v = [100 * np.mean([fired(r) for r in clips[k] if r[0] == c]) for k in ("positive", "negative") for c in ("room", "camera")]
        v += [sum(count(r) for r in quiet[k]) / h for k, h in hours.items()] + ([100 * np.mean([count(r) > 0 for r in recorded])] if recorded else [])
        print(f"| {name} | {th} | " + " | ".join(f"{x:.2f}" if n.startswith("alarms") else f"{x:.1f}" for n, x in zip(names, v)) + " |")
    for m, path in enumerate(models):
        streams = [r[1][m] for v in quiet.values() for r in v]
        for rate in a.rates:
            th = threshold(streams, sum(hours.values()), rate)
            row(f"{Path(path).stem} at ≤{rate}/h", f"{th:.3f}", lambda r: r[1][m].max() >= th, lambda r: alarms(r[1][m], th))
        late = [np.flatnonzero(r[1][m] >= th)[0] * 0.08 + r[2] for r in clips["positive"] if r[1][m].max() >= th]
        print(f"<!-- fires {np.median(late):+.2f} s from the end of the word (median) -->" if late else "<!-- never fires -->")
    row("sherpa now", "", lambda r: r[3] is not None, lambda r: r[2])
    late = [r[3] for r in clips["positive"] if r[3] is not None]
    print(f"<!-- sherpa fires {np.median(late):+.2f} s from the end of the word (median) -->" if late else "")


if __name__ == "__main__":
    main()
