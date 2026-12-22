"""Synthesize the wake word, its near misses and commands in Spanish: Piper voices and blended Supertonic voices.

Voices garble a name now and then, some most of the time, and a garbled wake word teaches the wrong sound:
gocalis's recognizer listens to every wake word clip, and what it does not hear is spoken again or left out.
"""
import argparse
import difflib
import os
import re
import struct
from concurrent.futures import ProcessPoolExecutor

import numpy as np
import soundfile as sf
import soxr
import yaml

from audio import DATA, HOME, LEAD, RATE, trim

MODELS = os.path.join(os.environ.get("GOCALIS_DIR", os.path.join(os.path.dirname(__file__), "../..")), "models")
SUPERTONIC = f"{MODELS}/supertonic"
RECOGNIZER = f"{MODELS}/sherpa-onnx-nemo-fast-conformer-transducer-es-1424-int8"
_piper, _super, _asr = {}, {}, []


def heard(x, name):
    """How like `name` the recognizer finds x to be, 0 to 1."""
    import sherpa_onnx as so
    if not _asr:
        part = lambda n: f"{RECOGNIZER}/{n}.int8.onnx"
        _asr.append(so.OfflineRecognizer.from_transducer(encoder=part("encoder"), decoder=part("decoder"), joiner=part("joiner"),
                                                         tokens=f"{RECOGNIZER}/tokens.txt", model_type="nemo_transducer", num_threads=1))
    s = _asr[0].create_stream()
    s.accept_waveform(RATE, np.pad(x, RATE // 2))
    _asr[0].decode_stream(s)
    text = re.sub(r"[^a-záéíóúñü]", "", s.result.text.lower())
    n = len(name)
    return max((difflib.SequenceMatcher(None, name, text[i: i + n]).ratio() for i in range(max(1, len(text) - n + 1))), default=0)


def blend_voices(cfg):
    """A Supertonic voice file of new speakers, each a mix of two or three training voices."""
    raw = open(f"{SUPERTONIC}/voice.bin", "rb").read()
    head = struct.unpack("<6q", raw[:48])
    n, a, b = head[0], head[1] * head[2], head[4] * head[5]
    v = np.frombuffer(raw[48:], np.float32)
    ttl, dp = v[: n * a].reshape(n, a), v[n * a:].reshape(n, b)
    rng, train = np.random.default_rng(7), [i for i in range(n) if i not in cfg["test_voices"]["supertonic"]]
    w = np.zeros((cfg["supertonic_blends"], n), np.float32)
    for row in w:
        k = rng.choice(train, rng.integers(2, 4), replace=False)
        row[k] = rng.dirichlet(np.ones(len(k)))
    out = HOME / cfg["name"] / "blends.bin"
    out.parent.mkdir(parents=True, exist_ok=True)
    out.write_bytes(struct.pack("<6q", len(w), *head[1:3], len(w), *head[4:6]) + (w @ ttl).tobytes() + (w @ dp).tobytes())
    return str(out)


def piper(voice, speaker, text, rng):
    import onnxruntime as ort
    from piper_tts import PiperVoice, SynthesisConfig
    if voice not in _piper:
        _piper[voice] = PiperVoice.load(DATA / "voices" / f"{voice}.onnx")
        # One thread a worker: Piper's own session takes every core, and the workers then fight.
        o = ort.SessionOptions()
        o.intra_op_num_threads = 1
        _piper[voice].session = ort.InferenceSession(str(DATA / "voices" / f"{voice}.onnx"), o, providers=["CPUExecutionProvider"])
    v = _piper[voice]
    c = SynthesisConfig(speaker_id=speaker, length_scale=rng.uniform(0.85, 1.35), noise_scale=rng.uniform(0.3, 0.8), noise_w_scale=rng.uniform(0.4, 0.9))
    return np.concatenate([k.audio_float_array for k in v.synthesize(text, c)]), v.config.sample_rate


def supertonic(styles, sid, text, rng):
    import sherpa_onnx as so
    if styles not in _super:
        d = SUPERTONIC
        m = so.OfflineTtsSupertonicModelConfig(
            duration_predictor=f"{d}/duration_predictor.int8.onnx", text_encoder=f"{d}/text_encoder.int8.onnx",
            vector_estimator=f"{d}/vector_estimator.int8.onnx", vocoder=f"{d}/vocoder.int8.onnx",
            tts_json=f"{d}/tts.json", unicode_indexer=f"{d}/unicode_indexer.bin", voice_style=styles)
        _super[styles] = so.OfflineTts(so.OfflineTtsConfig(model=so.OfflineTtsModelConfig(supertonic=m, num_threads=1)))
    g = so.GenerationConfig()
    g.sid, g.num_steps, g.speed, g.extra = sid, 5, rng.uniform(0.85, 1.2), {"lang": "es"}
    a = _super[styles].generate(text, g)
    return np.asarray(a.samples, np.float32), a.sample_rate


def job(args):
    path, kind, voice, speaker, text, seed, name = args
    if os.path.exists(path):
        return 0
    rng = np.random.default_rng(seed)
    for _ in range(3):
        x, sr = (piper if kind == "piper" else supertonic)(voice, speaker, text, rng)
        x = trim(soxr.resample(x, sr, RATE))
        x = x * 0.7 / max(np.abs(x).max(), 1e-6)
        if len(x) >= LEAD + 0.25 * RATE and (not name or heard(x, name) >= 0.8):
            sf.write(path + ".tmp", x, RATE, format="WAV", subtype="PCM_16")
            os.rename(path + ".tmp", path)
            return 1
    return 0


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--config", default=os.path.join(os.path.dirname(__file__), "ambrosio.yaml"))
    p.add_argument("--size", default="pilot")
    p.add_argument("--only", choices=("train", "test"), help="just this split")
    p.add_argument("--workers", type=int, default=2)
    a = p.parse_args()
    cfg = yaml.safe_load(open(a.config))
    size, held = cfg["sizes"][a.size], cfg["test_voices"]
    blends = blend_voices(cfg)
    voices = [q.stem for q in sorted((DATA / "voices").glob("*.onnx"))]
    speakers = {"train": [("piper", v, None) for v in voices if v not in held["piper"]],
                "test": [("piper", v, s) for v in held["piper"] for s in (0, 1)] + [("supertonic", f"{SUPERTONIC}/voice.bin", s) for s in held["supertonic"]]}
    negatives = [t.capitalize() + "." for t in cfg["near_misses"]] * 2 + [c.capitalize() + "." for c in cfg["commands"]]
    jobs = []
    for split in (a.only,) if a.only else ("train", "test"):
        for label, texts in (("positive", cfg["positive"]), ("negative", negatives)):
            out = HOME / cfg["name"] / "clips" / f"{label}_{split}"
            out.mkdir(parents=True, exist_ok=True)
            rng = np.random.default_rng([split == "test", label == "negative"])
            for i in range(size[label if split == "train" else f"{label}_test"]):
                # Half the training clips come from the blended voices, the rest from Piper's.
                if split == "train" and rng.random() < 0.5:
                    who = ("supertonic", blends, int(rng.integers(cfg["supertonic_blends"])))
                else:
                    who = speakers[split][rng.integers(len(speakers[split]))]
                jobs.append((str(out / f"{i:05d}.wav"), *who, texts[rng.integers(len(texts))], [i, split == "test", label == "negative"], cfg["name"] if label == "positive" else None))
    jobs.sort(key=lambda j: (j[1], j[2]))
    done = 0
    with ProcessPoolExecutor(a.workers) as pool:
        for i, n in enumerate(pool.map(job, jobs, chunksize=8), 1):
            done += n
            if i % 200 == 0 or i == len(jobs):
                print(f"{i}/{len(jobs)} clips ({done} new)", flush=True)


if __name__ == "__main__":
    main()
