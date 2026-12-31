# The speech recognizers compared

Measured on 2026-12-31 on a 4-core x86 VM (Xeon 2.1 GHz with AVX-512), in
Spanish. **Not measured on a Raspberry Pi**: its CPU has other instructions, so
the order may change there. Repeat it on yours (last section) before choosing.

| engine | model |
|---|---|
| `tinyasr` | `en-es-it-pt`, tinyasr `c2e03f2`, 39 MB with its VAD |
| `nemo_transducer` | `sherpa-onnx-nemo-fast-conformer-transducer-es-1424-int8`, 136 MB |
| `moonshine` | `sherpa-onnx-moonshine-base-es-quantized-2026-02-27`, 65 MB |
| `whisper` | `sherpa-onnx-whisper-tiny` int8, 103 MB |

## CPU and memory

18 synthesized commands of about 2.8 s, one process per engine, nothing else
running. Memory is the peak of the whole process, some 17 MiB of which is there
before any model is loaded.

| engine | median, 1 thread | median, 4 threads | CPU s per s of audio (1 / 4 threads) | peak memory (1 / 4 threads) | load |
|---|---|---|---|---|---|
| tinyasr | 65 ms | 47 ms | 0.024 / 0.044 | 82 / 99 MiB | 0.2 s |
| nemo_transducer | 74 ms | 92 ms | 0.027 / 0.133 | 271 / 274 MiB | 1.0 s |
| whisper | 382 ms | 213 ms | 0.133 / 0.266 | 268 / 279 MiB | 0.4 s |
| moonshine | 1778 ms | 803 ms | 0.656 / 1.152 | 618 / 620 MiB | 0.6 s |

Memory grows with the length of the audio. On one 118 s clip tinyasr peaked at
178 MiB, and NeMo at 1783 MiB while writing nothing but `<unk>` (at 90 s: 1475
MiB, and the text was fine). `asr` with `audio_base64` is cut into pieces of 8 s
and is safe from that; with `audio_file` it is not cut.

## Errors

Word error rate (lower is better).

| recordings | tinyasr | nemo_transducer | moonshine | whisper |
|---|---|---|---|---|
| FLEURS es_419: read, clean (50) | 4.8% | 6.2% | **3.0%** | 32.9% |
| MInDS-14 es-ES: phone calls, 8 kHz G.711 (110) | **14.2%** | 18.6% | 15.6% | 58.0% |
| "Ambrosio, …" commands, synthesized (85) | 4.9% | 4.9% | **2.3%** | 34.4% |
| the same, 8 kHz G.711, quiet and noisy (85) | 16.7% | 17.4% | **5.6%** | 57.9% |

On more recordings, tinyasr against NeMo: 18.1% against 21.2% on 370 of the
phone calls (95% interval of the difference: 2.0 to 4.2 points), and 5.1%
against 6.4% on 137 of FLEURS (0.0 to 2.6 points).

MInDS's reference texts have errors of their own, so its rates are too high for
every engine. The commands are five synthesized voices.

## tinyasr's hotwords

"Ambrosio" as a hotword, on the quiet 8 kHz commands. "Wake word" counts the
transcripts that hold it as `kws.verify` judges (similarity 0.75).

| `hotwords_score` | WER | nothing written | wake word |
|---|---|---|---|
| none | 16.7% | 6 of 85 | 78 of 85 |
| 4 | 16.7% | 6 | 78 |
| 7 (default) | 9.0% | 0 | 85 |

At 7 it never wrote the wake word in 420 recordings of other speech and 24 of
noise, and near misses ("ambrosía", "ambos hijos") passed for it as often as
without: the ones that say "ambrosía", which `confusables` is for. At 9 it wrote
it in more of the near misses, and at 12 it replaces other words.

## Repeating it

```bash
./scripts/build_tinyasr.sh && ./scripts/download_tinyasr_model.sh
sudo systemctl stop gocalis   # it would compete for the CPU
go run -tags tinyasr ./tools/asrbench -audio <directory of recordings> \
  -threads 1,2,4 -phrases ambrosio -hotwords Ambrosio -out transcripts.jsonl
```

The recordings can be the `*-asr.wav` files of a node's `diagnostics`: what the
recognizer was really given. `NAME.txt` next to `NAME.wav` with what is said in
it adds the error rate. An engine whose model is not there is skipped.
