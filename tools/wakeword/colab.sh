#!/usr/bin/env bash
# Train LiveKit's networks on a Colab GPU and bring the models back: colab.sh [name] [steps]
# The clips come from generate.py. The session is stopped at the end whatever happens; about 1.5 compute
# units and 75 minutes at 5000 steps on a T4. Needs the `colab` command, signed in.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
name=${1:-full} steps=${2:-5000} s=wakeword
home=${WAKEWORD_HOME:-$HOME/wakeword-training}/ambrosio
tmp=$(mktemp -d "$home/.colab.XXXX")
colab new -s $s --gpu T4 | tail -1
trap 'colab stop -s $s | tail -1; rm -rf "$tmp"' EXIT

up() { colab upload -s $s "$1" "/content/$(basename "$1")" | grep -q Uploaded || { echo "upload failed: $1"; exit 1; }; }
tar czf "$tmp/kit.tgz" -C "$here/.." wakeword
tar cf - -C "$home/clips" positive_train negative_train | split -b 40M - "$tmp/clips.part."   # larger uploads time out
for f in "$tmp"/*; do up "$f"; done
cat > "$tmp/start.py" <<PY
import subprocess
open("/content/run.sh", "w").write("""
export WAKEWORD_HOME=/content/ww; mkdir -p /content/ww/ambrosio/clips /content/kit
cat /content/clips.part.* | tar xf - -C /content/ww/ambrosio/clips && tar xzf /content/kit.tgz -C /content/kit &&
pip install -q 'livekit-wakeword[train]==2.2.0' onnxsim 2>&1 | grep -v requires
cd /content/kit/wakeword && python3 -W ignore train_livekit.py --size $name --steps $steps
echo "exit \$?"
""")
subprocess.Popen("nohup bash /content/run.sh > /content/run.log 2>&1", shell=True, start_new_session=True)
PY
colab exec -s $s -f "$tmp/start.py" > /dev/null

# It runs on its own there: a dropped connection only costs one look.
last=""
for _ in $(seq 360); do
  sleep 30
  log=$(echo "!tr '\r' '\n' < /content/run.log | grep -a 'step [0-9]\|calibration:\|^dataset\|^[A-Za-z.]*Error\|^exit' | grep -v 'HTTP Request' | tail -1" | timeout 60 colab exec -s $s 2>/dev/null | tail -1) || continue
  [ "$log" = "$last" ] || { echo "$log"; last=$log; }
  case $log in exit*) break ;; esac
done
[ "$log" = "exit 0" ] || { echo "training did not finish: $log"; exit 1; }
for m in livekit livekit_micro; do colab download -s $s "/content/ww/ambrosio/ambrosio-$name-$m.onnx" "$home/ambrosio-$name-$m.onnx" | tail -1; done
