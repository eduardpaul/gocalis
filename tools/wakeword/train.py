"""Train the wake word's classifier on openWakeWord's features and export it as ONNX.

The network, the loss and the schedule are openWakeWord's own (openwakeword.train.Model). The data
is read here instead of by its train.py, which keeps several copies of the validation set in memory.
"""
import argparse
import json
import logging
import os
import warnings
from concurrent.futures import ProcessPoolExecutor

import numpy as np
import scipy.special
import yaml

from audio import DATA, HOME, LEAD, RATE, Features, Room, following, in_turn, level, load, pieces, place, spanish, trim

if not hasattr(scipy.special, "sph_harm"):  # acoustics (an openWakeWord import) wants the old name
    scipy.special.sph_harm = lambda m, n, t, p: scipy.special.sph_harm_y(n, m, p, t)
warnings.filterwarnings("ignore")
_w = {}


def _init(seed, neg):
    _w["room"] = Room(np.random.default_rng([seed, os.getpid()]))
    _w["features"] = Features()
    _w["negatives"] = neg


def clip_windows(args):
    path, positive, n = args
    room, f, rng = _w["room"], _w["features"], _w["room"].rng
    x, out = trim(load(path)) if positive else load(path), []
    for _ in range(n):
        other = lambda p: load(rng.choice(_w["negatives"])) if rng.random() < p else None
        if positive:
            # The word has just ended: up to 240 ms ago, with a command already under way in 4 of 10.
            before, after = other(0.3), other(0.4)
            w = place(x, int(rng.uniform(0, 0.24) * RATE), before, None if after is None else following(after, rng.uniform(0, 0.1)))
        else:
            w = place(x, int(rng.uniform(0, max(0.24, 2 - len(x) / RATE)) * RATE), other(0.3), other(0.3))
        out.append(f.window(room.hear(w, level(x))))
    return np.stack(out).astype(np.float16)


def half_windows(path):
    """The first half of the wake word alone, which must not fire."""
    room, rng, x = _w["room"], _w["room"].rng, load(path)
    x = x[: LEAD + int((len(x) - LEAD) * rng.uniform(0.35, 0.6))]
    return _w["features"].window(room.hear(place(x, int(rng.uniform(0, 1) * RATE)), level(x)))[None].astype(np.float16)


def stream_features(args):
    x, dirty = args
    if isinstance(x, (str, os.PathLike)):
        x = load(x)
    room = _w["room"]
    return _w["features"].stream(room.hear(x, level(x)) if dirty else x).astype(np.float16)


def features(cfg, size, out, workers):
    """Compute what is missing of the feature files; each is written whole or not at all."""
    clips = HOME / cfg["name"] / "clips"
    house = HOME / cfg["name"] / "household" / "train"
    pos, neg = sorted((clips / "positive_train").glob("*.wav")), sorted((clips / "negative_train").glob("*.wav"))
    if not pos or not neg:
        raise SystemExit("no clips: run generate.py first")
    n = size["windows"]
    real_pos, real_neg = sorted((house / "positive").glob("*.wav")), sorted((house / "negative").glob("*.wav"))
    work = {
        "val_positive": (clip_windows, [(p, True, 1) for p in pos[::10]]),
        "val_negative": (clip_windows, [(p, False, 1) for p in neg[::10]]),
        "positive": (clip_windows, [(p, True, n) for i, p in enumerate(pos) if i % 10] + [(p, True, 40) for p in real_pos]),
        "adversarial": (clip_windows, [(p, False, n) for i, p in enumerate(neg) if i % 10]),
        "half": (half_windows, pos),
        "noise": (stream_features, ((p, True) for p in sorted((DATA / "noise").glob("*.wav")))),
        "speech_es": (stream_features, ((x, True) for x in spanish(["9_hours", "dev"], size["speech_hours"], cfg["name"]))),
    }
    if real_neg:
        work["household"] = (stream_features, ((x, False) for p in real_neg for x in pieces(p)))
    out.mkdir(parents=True, exist_ok=True)
    with ProcessPoolExecutor(workers, initializer=_init, initargs=(1, neg)) as pool:
        for name, (fn, items) in work.items():
            if (out / f"{name}.npy").exists():
                continue
            x = np.concatenate(list(in_turn(pool, fn, items)))
            np.save(out / "tmp.npy", x)
            os.rename(out / "tmp.npy", out / f"{name}.npy")
            print(f"features: {name} {x.shape}", flush=True)


class Batches:
    """Endless training batches: openWakeWord's 2000 h of general audio, and ours."""

    per_class = {"acav": 768, "speech_es": 192, "household": 192, "noise": 64, "adversarial": 80, "half": 20, "positive": 80}

    def __init__(self, folder, seed=3):
        self.rng = np.random.default_rng(seed)
        self.sets = {n: np.load(folder / f"{n}.npy") for n in self.per_class if (folder / f"{n}.npy").exists()}
        self.sets["acav"] = np.load(DATA / "negatives" / "openwakeword_features_ACAV100M_2000_hrs_16bit.npy", mmap_mode="r")

    def take(self, x, n):
        if x.ndim == 3 and len(x) > 1e6:  # on disk: blocks of neighbours, or it is all seeks
            at = self.rng.integers(0, len(x) - 32, n // 32)
            return np.concatenate([x[i: i + 32] for i in at])
        if x.ndim == 3:
            return x[self.rng.integers(0, len(x), n)]
        at = self.rng.integers(0, len(x) - 16, n)
        return x[at[:, None] + np.arange(16)]

    def __iter__(self):
        import torch
        while True:
            xs = {k: self.take(self.sets[k], n) for k, n in self.per_class.items() if k in self.sets}
            y = np.concatenate([np.full(len(x), k == "positive", np.float32) for k, x in xs.items()])
            yield torch.from_numpy(np.concatenate(list(xs.values())).astype(np.float32)), torch.from_numpy(y)


class Windows:
    """Every 80 ms window of a long recording's features, a batch at a time (never all in memory)."""

    def __init__(self, *streams):
        self.streams = [np.lib.stride_tricks.sliding_window_view(s, 16, axis=0).swapaxes(1, 2) for s in streams]
        self.hours = sum(map(len, streams)) * 0.08 / 3600

    def __iter__(self):
        import torch
        for s in self.streams:
            for i in range(0, len(s), 8192):
                x = torch.from_numpy(s[i: i + 8192].astype(np.float32))
                yield x, torch.zeros(len(x))


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--config", default=os.path.join(os.path.dirname(__file__), "ambrosio.yaml"))
    p.add_argument("--size", default="pilot")
    p.add_argument("--workers", type=int, default=2)
    p.add_argument("--steps", type=int)
    a = p.parse_args()
    cfg = yaml.safe_load(open(a.config))
    size, home = cfg["sizes"][a.size], HOME / cfg["name"]
    folder = home / f"features-{a.size}"
    features(cfg, size, folder, a.workers)

    import torch
    from openwakeword.train import Model
    logging.basicConfig(level=logging.INFO, format="%(message)s")
    torch.set_num_threads(a.workers)
    torch.manual_seed(1)
    val = [np.load(folder / f"val_{k}.npy").astype(np.float32) for k in ("positive", "negative")]
    x_val = [(torch.from_numpy(np.concatenate(val)), torch.cat([torch.ones(len(val[0])), torch.zeros(len(val[1]))]))]
    fp_val = Windows(np.load(DATA / "negatives" / "validation_set_features.npy", mmap_mode="r"))
    model = Model(n_classes=1, input_shape=(16, 96), model_type="dnn", layer_dim=64, seconds_per_example=2)
    best = model.auto_train(Batches(folder), x_val, fp_val, steps=a.steps or size["steps"], max_negative_weight=1500, target_fp_per_hour=0.2)
    out = home / f"{cfg['name']}-{a.size}.onnx"
    torch.onnx.export(best.eval().cpu(), (torch.rand(1, 16, 96),), str(out), input_names=["features"], output_names=["score"], external_data=False)
    print(json.dumps({"model": str(out), "bytes": out.stat().st_size, "general_audio_hours": round(fp_val.hours, 1)}))


if __name__ == "__main__":
    main()
