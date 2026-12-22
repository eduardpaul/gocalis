"""Measure a wake word model, and sherpa's spotter beside it, on speakers it was not trained on.

Recall in a room and through a camera's 8 kHz microphone, near misses that fire, and false alarms per
hour of read Spanish speech. Recordings in <name>/household/test/{positive,negative} are measured apart:
those are the numbers to choose the threshold by.
"""
import argparse
import os
from concurrent.futures import ProcessPoolExecutor
from pathlib import Path

import numpy as np
import onnxruntime as ort
import yaml

from audio import HOME, RATE, Features, Room, level, load, spanish

REPO = Path(os.environ.get("GOCALIS_DIR", Path(__file__).resolve().parents[2]))
KWS = REPO / "models/sherpa-onnx-kws-zipformer-gigaspeech-3.3M-2024-01-01"
_w = {}


def _init(model):
    import sherpa_onnx as so
    o = ort.SessionOptions()
    o.intra_op_num_threads = 1
    o.log_severity_level = 3
    _w.update(features=Features(), cls=ort.InferenceSession(model, o, providers=["CPUExecutionProvider"]))
    part = lambda n: str(KWS / f"{n}-epoch-12-avg-2-chunk-16-left-64.int8.onnx")
    _w["kws"] = so.KeywordSpotter(tokens=str(KWS / "tokens.txt"), encoder=part("encoder"), decoder=part("decoder"), joiner=part("joiner"),
                                  keywords_file=str(REPO / "keywords.txt"), keywords_threshold=0.25, num_threads=1)


def scores(x):
    f = np.concatenate([np.zeros((15, 96), np.float32), _w["features"].stream(x)])
    name = _w["cls"].get_inputs()[0].name
    return np.array([_w["cls"].run(None, {name: f[None, i: i + 16]})[0].item() for i in range(len(f) - 15)])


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
    s = np.concatenate([np.zeros(int(1.5 * RATE), np.float32), x, load(follow) if follow else np.zeros(0, np.float32), np.zeros(RATE, np.float32)])
    s = Room(rng).hear(s, level(x), snr=(3, 20), p_camera=float(cond == "camera"))
    a, end = 1.5, 1.5 + len(x) / RATE
    sc = scores(s)[int(a / 0.08): int((end + 0.8) / 0.08) + 1]
    at = [t for t in spotter(s) if a <= t <= end + 0.8]
    # When each fired, from the end of the word: kws.one_breath looks for a command after that.
    fired = np.flatnonzero(sc >= 0.5)
    return cond, sc.max(), bool(at), (int(a / 0.08) + fired[0] + 1) * 0.08 - end if len(fired) else None, at[0] - end if at else None


def long(args):
    x, seed = args
    if seed is not None:
        x = Room(np.random.default_rng(seed)).hear(x, level(x), snr=(5, 25), p_camera=0.5)
    return len(x) / RATE / 3600, scores(x), len(spotter(x))


def alarms(sc, th, hold=25):
    """Detections at th, one per two seconds."""
    n, last = 0, -hold
    for i in np.flatnonzero(sc >= th):
        if i - last >= hold:
            n, last = n + 1, i
    return n


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--config", default=os.path.join(os.path.dirname(__file__), "ambrosio.yaml"))
    p.add_argument("--size", default="pilot")
    p.add_argument("--model")
    p.add_argument("--workers", type=int, default=2)
    a = p.parse_args()
    cfg = yaml.safe_load(open(a.config))
    home, size = HOME / cfg["name"], cfg["sizes"][a.size]
    model = a.model or str(home / f"{cfg['name']}-{a.size}.onnx")
    neg = sorted((home / "clips/negative_test").glob("*.wav"))
    jobs = {k: [(q, c, neg[i % len(neg)] if i % 2 and k == "positive" else None, [i, c == "camera"]) for c in ("room", "camera") for i, q in
                enumerate(sorted((home / f"clips/{k}_test").glob("*.wav")))] for k in ("positive", "negative")}
    ths = (0.3, 0.5, 0.7, 0.8, 0.9, 0.95)
    rows, late = [], {}
    with ProcessPoolExecutor(a.workers, initializer=_init, initargs=(model,)) as pool:
        for kind, js in jobs.items():
            r = list(pool.map(clip, js, chunksize=4))
            if kind == "positive":
                late = {n: [x[i] for x in r if x[i] is not None] for n, i in (("model at 0.5", 3), ("sherpa", 4))}
            for c in ("room", "camera"):
                s, k = np.array([x[1] for x in r if x[0] == c]), np.mean([x[2] for x in r if x[0] == c])
                what = "wake words heard" if kind == "positive" else "near misses that fire"
                rows.append((f"{what}, {c} (%, {len(s)})", [100 * np.mean(s >= t) for t in ths], 100 * k))
        def hours(name, items):
            r = list(pool.map(long, items, chunksize=2))
            h = sum(x[0] for x in r)
            rows.append((f"{name} (per hour, {h:.1f} h)", [sum(alarms(x[1], t) for x in r) / h for t in ths], sum(x[2] for x in r) / h))
        hours("false alarms, Spanish speech", ((x, i) for i, x in enumerate(spanish(["test"], size["eval_hours"]))))
        house = home / "household/test"
        if real := sorted((house / "positive").glob("*.wav")):
            r = [(x[1].max(), x[2] > 0) for x in pool.map(long, [(load(q), None) for q in real])]
            rows.append((f"HOUSEHOLD wake words heard (%, {len(r)})", [100 * np.mean([s >= t for s, _ in r]) for t in ths], 100 * np.mean([k for _, k in r])))
        if real := sorted((house / "negative").glob("*.wav")):
            hours("HOUSEHOLD false alarms", ((load(q), None) for q in real))
    print("| | " + " | ".join(f"≥{t}" for t in ths) + " | sherpa now |\n|---" * 1 + "|---" * (len(ths) + 1) + "|")
    for name, v, k in rows:
        print(f"| {name} | " + " | ".join(f"{x:.1f}" for x in v) + f" | {k:.1f} |")
    for name, t in late.items():
        if t:
            print(f"fires after the end of the word, {name}: median %.2f s, 10%% before %.2f, 90%% before %.2f" % tuple(np.percentile(t, (50, 10, 90))))


if __name__ == "__main__":
    main()
