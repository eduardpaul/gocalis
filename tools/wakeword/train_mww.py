"""Train a microWakeWord model on the clips generate.py made, heard as train.py hears them.

microWakeWord's own trainer does the training and the export (a streaming, quantized .tflite). Its published
negative features (setup.sh --mww-negatives, 5.6 GB) are used when they are there: a usable model needs them.
"""
import argparse
import os
import shutil
import subprocess
import sys
from pathlib import Path

import numpy as np
import yaml

from audio import DATA, HOME, RATE, Room, level, load, place, spanish


def write(folder, split, name, spectrograms):
    from mmap_ninja.ragged import RaggedMmap
    out = folder / split / f"{name}_mmap"
    if out.exists():
        return
    out.parent.mkdir(parents=True, exist_ok=True)
    tmp = out.with_suffix(".tmp")
    shutil.rmtree(tmp, ignore_errors=True)
    RaggedMmap.from_generator(out_dir=str(tmp), sample_generator=spectrograms, batch_size=64, verbose=False)
    tmp.rename(out)


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--config", default=os.path.join(os.path.dirname(__file__), "ambrosio.yaml"))
    p.add_argument("--size", default="pilot")
    p.add_argument("--steps", type=int)
    a = p.parse_args()
    from microwakeword.audio.audio_utils import generate_features_for_clip
    cfg = yaml.safe_load(open(a.config))
    size, home = cfg["sizes"][a.size], HOME / cfg["name"]
    out, room = home / f"mww-{a.size}", Room(np.random.default_rng(5))
    rng = room.rng
    spec = lambda x: generate_features_for_clip(x, 10)

    def clips(label, part, n):
        paths = sorted((home / "clips" / f"{label}_train").glob("*.wav"))
        paths = [q for i, q in enumerate(paths) if (i % 10 > 1) == (part == "training") and (part == "training" or i % 10 == (part == "testing"))]
        for q in paths:
            for _ in range(n):
                x = load(q)
                yield spec(room.hear(place(x, int(rng.uniform(0, 0.2) * RATE)), level(x)))

    sets = []
    for label in ("positive", "negative"):
        d = out / label
        for part in ("training", "validation", "testing"):
            write(d, part, label, clips(label, part, size["windows"] if part == "training" else 1))
        sets.append((d, 2.0 if label == "positive" else 4.0, label == "positive", "truncate_start"))
    d, h = out / "speech_es", size["speech_hours"]
    for part, src, hours in (("training", ["9_hours"], h * 0.6), ("validation_ambient", ["dev"], h * 0.2), ("testing_ambient", ["test"], h * 0.2)):
        write(d, part, "speech", (spec(room.hear(x, level(x))) for x in spanish(src, hours)))
    sets.append((d, 6.0, False, "random"))
    for name, w in (("speech", 10.0), ("dinner_party", 10.0), ("no_speech", 5.0), ("dinner_party_eval", 0.0)):
        if (DATA / "mww-negatives" / name).exists():
            sets.append((DATA / "mww-negatives" / name, w, False, "split" if not w else "random"))
    config = {
        "window_step_ms": 10, "train_dir": str(out / "model"),
        "features": [{"features_dir": str(q), "sampling_weight": w, "penalty_weight": 1.0, "truth": y, "truncation_strategy": s, "type": "mmap"} for q, w, y, s in sets],
        "training_steps": [a.steps or size["steps"]], "positive_class_weight": [1], "negative_class_weight": [20], "learning_rates": [0.001], "batch_size": 128,
        "time_mask_max_size": [0], "time_mask_count": [0], "freq_mask_max_size": [0], "freq_mask_count": [0],
        "eval_step_interval": 500 if (a.steps or size["steps"]) > 500 else 50, "clip_duration_ms": 1500, "target_minimization": 0.9, "minimization_metric": None, "maximization_metric": "average_viable_recall",
    }
    (out / "training.yaml").write_text(yaml.safe_dump(config))
    subprocess.run([sys.executable, "-m", "microwakeword.model_train_eval", "--training_config", str(out / "training.yaml"), "--train", "1", "--restore_checkpoint", "1",
                    "--test_tflite_streaming_quantized", "1", "--use_weights", "best_weights", "mixednet", "--pointwise_filters", "64,64,64,64", "--repeat_in_block", "1,1,1,1",
                    "--mixconv_kernel_sizes", "[5],[7,11],[9,15],[23]", "--residual_connection", "0,0,0,0", "--first_conv_filters", "32", "--first_conv_kernel_size", "5", "--stride", "3"], check=True)
    made = out / "model" / "tflite_stream_state_internal_quant" / "stream_state_internal_quant.tflite"
    final = home / f"{cfg['name']}-{a.size}.tflite"
    shutil.copy(made, final)
    print("model:", final)


if __name__ == "__main__":
    main()
