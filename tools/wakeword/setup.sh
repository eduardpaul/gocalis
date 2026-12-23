#!/usr/bin/env bash
# Set up what training a wake word needs, outside the repository: $WAKEWORD_HOME (~/wakeword-training).
#   setup.sh                   openWakeWord: Python environment, base models, voices, rooms, noise, Spanish speech (1.5 GB)
#   setup.sh --negatives       and its 2000 h of general audio, as features (17 GB); training needs it
#   setup.sh --home            what a home sounds like, for evaluate.py (2 GB)
# What is already there is kept, so it can be run again after a failure.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
home=${WAKEWORD_HOME:-$HOME/wakeword-training}
hf=https://huggingface.co
mkdir -p "$home"/data/{oww-base,voices,negatives,speech-es,home}

get() { # url file: resumes, and the file has its name only once it is whole
  [ -s "$2" ] && return
  curl -sSfL --retry 5 -C - -o "$2.part" "$1" && mv "$2.part" "$2" && echo "got $(basename "$2")"
}

oww() {
  [ -x "$home/venv-oww/bin/python" ] || python3 -m venv "$home/venv-oww"
  "$home/venv-oww/bin/pip" install -q --index-url https://download.pytorch.org/whl/cpu --extra-index-url https://pypi.org/simple -r "$here/requirements-oww.txt"
  "$home/venv-oww/bin/pip" install -q --no-deps "openwakeword @ git+https://github.com/dscripka/openWakeWord@368c037"
}

data() {
  local base=https://github.com/dscripka/openWakeWord/releases/download/v0.5.1 v l n q e f pids=()
  for f in melspectrogram embedding_model; do get $base/$f.onnx "$home/data/oww-base/$f.onnx" & pids+=($!); done
  # Not es_MX/ald: the recognizer hears "Ambrosio" in 3 of 30 of its clips.
  for v in es_AR/daniela/high es_ES/carlfm/medium es_ES/davefx/medium es_ES/sharvard/medium es_MX/claude/high; do
    IFS=/ read -r l n q <<<"$v"
    for e in onnx onnx.json; do get "$hf/rhasspy/piper-voices/resolve/main/es/$v/$l-$n-$q.$e" "$home/data/voices/$l-$n-$q.$e" & pids+=($!); done
  done
  for f in 9_hours dev test; do get "$hf/datasets/facebook/multilingual_librispeech/resolve/main/spanish/$f-00000-of-00001.parquet" "$home/data/speech-es/$f.parquet" & pids+=($!); done
  get $hf/datasets/davidscripka/openwakeword_features/resolve/main/validation_set_features.npy "$home/data/negatives/validation_set_features.npy" & pids+=($!)
  get $hf/datasets/agkphysics/AudioSet/resolve/main/data/bal_train/00.parquet "$home/data/audioset-bal-00.parquet" & pids+=($!)
  for p in "${pids[@]}"; do wait "$p"; done
  # rirs and noise have their names only once they are whole.
  if [ ! -d "$home/data/rirs" ]; then
    rm -rf "$home/data/rirs.part" && mkdir "$home/data/rirs.part"
    curl -sSfL "$hf/api/datasets/davidscripka/MIT_environmental_impulse_responses/tree/main/16khz" |
      python3 -c 'import json,sys; [print(sys.argv[1] + f["path"]) for f in json.load(sys.stdin)]' "$hf/datasets/davidscripka/MIT_environmental_impulse_responses/resolve/main/" |
      (cd "$home/data/rirs.part" && xargs -P 8 -n 8 curl -sSfL --retry 5 --remote-name-all)
    mv "$home/data/rirs.part" "$home/data/rirs"
  fi
  if [ ! -d "$home/data/noise" ]; then
    rm -rf "$home/data/noise.part" && mkdir "$home/data/noise.part"
    "$home/venv-oww/bin/python" "$here/noise.py" "$home/data/audioset-bal-00.parquet" "$home/data/noise.part"
    mv "$home/data/noise.part" "$home/data/noise"
  fi
}

case "${1:-}" in
  "") oww; data ;;
  --negatives) get $hf/datasets/davidscripka/openwakeword_features/resolve/main/openwakeword_features_ACAV100M_2000_hrs_16bit.npy "$home/data/negatives/openwakeword_features_ACAV100M_2000_hrs_16bit.npy" ;;
  --home) for i in 00 01 02; do get $hf/datasets/agkphysics/AudioSet/resolve/main/data/eval/$i.parquet "$home/data/home/$i.parquet"; done ;;
  *) sed -n '2,7p' "$0"; exit 2 ;;
esac
echo "ready: $home"
