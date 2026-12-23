#!/usr/bin/env bash
# Train LiveKit's networks on a Colab GPU and bring the models back: colab.sh [size] [steps] [config]
# The clips come from generate.py. The session is stopped at the end whatever happens; about 1.5 compute
# units and 75 minutes at 5000 steps on a T4. Needs the `colab` command, signed in.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
size=${1:-full} steps=${2:-5000} config=${3:-$here/ambrosio.yaml} s=wakeword
word=$(sed -n 's/^name: *\([^ #]*\).*/\1/p' "$config")
[ -n "$word" ] || { echo "no name in $config"; exit 1; }
home=${WAKEWORD_HOME:-$HOME/wakeword-training}/$word
tmp=$(mktemp -d "$home/.colab.XXXX")
trap '{ colab stop -s $s | tail -1; } || true; rm -rf "$tmp"' EXIT   # before `new`: it can fail with the machine taken
trap 'exit 130' INT TERM
colab new -s $s --gpu T4 | tail -1

up() { colab upload -s $s "$1" "/content/$(basename "$1")" | grep -q Uploaded || { echo "upload failed: $1"; exit 1; }; }
down() { # remote local: an hour's training is only there
  for _ in 1 2 3 4 5; do
    rm -f "$2.part"
    if colab download -s $s "$1" "$2.part" > /dev/null && [ -s "$2.part" ]; then mv "$2.part" "$2"; echo "got $2"; return; fi
    sleep 15
  done
  echo "download failed: $1"; return 1
}
cp "$config" "$tmp/config.yaml"
tar czf "$tmp/kit.tgz" -C "$here/.." wakeword
tar cf - -C "$home/clips" positive_train negative_train | split -b 40M - "$tmp/clips.part."   # larger uploads time out
for f in "$tmp"/*; do up "$f"; done
cat > "$tmp/start.py" <<PY
import subprocess
open("/content/run.sh", "w").write("""
export WAKEWORD_HOME=/content/ww; mkdir -p /content/ww/$word/clips /content/kit
cat /content/clips.part.* | tar xf - -C /content/ww/$word/clips && tar xzf /content/kit.tgz -C /content/kit &&
pip install -q 'livekit-wakeword[train]==2.2.0' onnxsim 2>&1 | grep -v requires
cd /content/kit/wakeword && python3 -W ignore train_livekit.py --config /content/config.yaml --size $size --steps $steps
echo "exit \$?"
""")
subprocess.Popen("nohup bash /content/run.sh > /content/run.log 2>&1", shell=True, start_new_session=True)
PY
colab exec -s $s -f "$tmp/start.py" > /dev/null

# It runs on its own there: a dropped connection only costs one look.
log="" last=""
for _ in $(seq 360); do
  sleep 30
  log=$(echo "!tr '\r' '\n' < /content/run.log | grep -a 'step [0-9]\|calibration:\|^dataset\|^[A-Za-z.]*Error\|^exit' | grep -v 'HTTP Request' | tail -1" | timeout 60 colab exec -s $s 2>/dev/null | tail -1) || continue
  [ "$log" = "$last" ] || { echo "$log"; last=$log; }
  case $log in exit*) break ;; esac
done
if [ "$log" != "exit 0" ]; then
  echo "training did not finish: $log"
  down /content/run.log "$home/colab-$size.log" || true
  exit 1
fi
failed=0
for m in livekit livekit_micro; do down "/content/ww/$word/$word-$size-$m.onnx" "$home/$word-$size-$m.onnx" || failed=1; done
exit $failed
