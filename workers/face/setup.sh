#!/bin/sh
# One-time setup for the face worker. Runs on a worker machine (PC/laptop),
# never on the low-resource Stainich server.
set -eu
cd "$(dirname "$0")"

PYTHON=${PYTHON:-python3.14}
if ! command -v "$PYTHON" >/dev/null 2>&1; then
  PYTHON=python3
fi

if [ ! -x .venv/bin/python ]; then
  "$PYTHON" -m venv .venv
fi
.venv/bin/pip install --disable-pip-version-check -q opencv-python-headless

if [ ! -f yunet.onnx ]; then
  echo "Downloading YuNet model (228 KB)..."
  curl -fsSL -o yunet.onnx \
    https://github.com/opencv/opencv_zoo/raw/main/models/face_detection_yunet/face_detection_yunet_2023mar.onnx
fi

echo "Face worker ready. Create a scoped key on the server:"
echo "  stainich apikey add --config /etc/stainich/config.yml \\"
echo "    --email you@example.com --name face-worker --permissions worker.jobs"
echo "Then run:"
echo "  STAINICH_KEY_FILE=/path/to/key .venv/bin/python worker.py"
