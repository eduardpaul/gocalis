"""Unpack the noise recordings (AudioSet, 10 s each) to 16 kHz WAV, without those that hold speech."""
import sys

import pyarrow.parquet as pq
import soundfile as sf

from audio import DATA, RATE, load

for path in sys.argv[1:]:
    n = 0
    for batch in pq.ParquetFile(path).iter_batches(batch_size=16):
        for r in batch.to_pylist():
            if any("speech" in l.lower() or "conversation" in l.lower() for l in r["human_labels"]):
                continue
            sf.write(DATA / "noise" / (r["video_id"].lstrip("-") + ".wav"), load(r["audio"]["bytes"]), RATE, subtype="PCM_16")
            n += 1
    print(f"{path}: {n} noises")
