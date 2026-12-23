"""Train LiveKit WakeWord v2 (the standard and the micro network) on generate.py's clips.

LiveKit's own setup buys its speech from LiveKit Cloud. Its trainer only reads a parquet dataset, so
this writes one from our clips: no account, and the same speech openWakeWord trains on. The network,
the augmentation, the schedule and the calibration are LiveKit's. Needs CUDA (see colab.md).
"""
import argparse
import logging
import os
import shutil

import numpy as np
import yaml

from audio import HOME, LEAD, RATE, load


def dataset(cfg, out):
    """Our training clips as livekit-wakeword-bench writes them."""
    from livekit_wakeword_bench.dataset import ShardWriter
    clips, rng = HOME / cfg["name"] / "clips", np.random.default_rng(5)
    pos, neg = (sorted((clips / f"{k}_train").glob("*.wav")) for k in ("positive", "negative"))
    shutil.rmtree(out, ignore_errors=True)
    w = ShardWriter(out, "train", RATE)
    for i, p in enumerate(pos):
        x = load(p)
        end = len(x) - 160   # trim() leaves 10 ms after the word
        # In LiveKit's sets 35% of the wake words are inside a sentence; ours are followed by a command.
        if rng.random() < 0.35:
            x = np.concatenate([x, load(neg[rng.integers(len(neg))])[LEAD - int(rng.uniform(0.05, 0.3) * RATE):]])
        t = dict(phrase_onset_s=LEAD / RATE, phrase_offset_s=end / RATE, onset_s=LEAD / RATE, offset_s=len(x) / RATE)
        w.add(x, dict(id=f"p{i:05d}", label=1, category="positive", wake_word=cfg["name"], **t))
    for i, p in enumerate(neg):
        x = load(p)
        w.add(x, dict(id=f"n{i:05d}", label=0, category="adversarial", wake_word=cfg["name"], onset_s=LEAD / RATE, offset_s=(len(x) - 160) / RATE))
    w.flush()
    counts = {"n_positive": len(pos), "n_adversarial": len(neg), "n_speech": 0}
    (out / "bench_config.yaml").write_text(yaml.safe_dump({"wake_word": cfg["name"], "language": "es", "tts": {"phonemes": False}, "splits": {"train": counts}}))
    return counts


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--config", default=os.path.join(os.path.dirname(__file__), "ambrosio.yaml"))
    p.add_argument("--size", default="compare")
    p.add_argument("--steps", type=int, default=5000)
    a = p.parse_args()
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(message)s")
    logging.getLogger("httpx").setLevel(logging.WARNING)
    from livekit.wakeword_train import WakeWordConfig, run_train
    cfg = yaml.safe_load(open(a.config))
    home = HOME / cfg["name"]
    n = dataset(cfg, home / "livekit" / "natural")
    print("dataset", n, flush=True)
    c = WakeWordConfig(wakeword=cfg["name"], model_name=f"{cfg['name']}-{a.size}-livekit", language="es", data_dir=home / "livekit", output_dir=home,
                       n_positive=n["n_positive"] // 2, n_confusable=n["n_adversarial"], n_sentence=0, steps=a.steps, micro_steps=a.steps)
    print("trained", run_train(c, "micro"), flush=True)   # the standard network first: it teaches the micro one


if __name__ == "__main__":
    main()
