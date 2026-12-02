#!/usr/bin/env bash
set -euo pipefail

image=${1:?pass the locally loaded image tag}
network="erabooru-smoke-$$-$RANDOM"
database="$network-db"
app="$network-app"

if [[ ${2:-} == cuda12 ]]; then
  docker run --rm --entrypoint sh "$image" -ec '
    deps=$(ldd /opt/onnxruntime/lib/libonnxruntime_providers_cuda.so)
    printf "%s\n" "$deps"
    # The NVIDIA container runtime supplies the host driver on GPU machines.
    ! printf "%s\n" "$deps" | grep "not found" | grep -vE "^[[:space:]]*libcuda\.so\.1 => not found$"
  '
fi

docker run --rm --entrypoint sh "$image" -ec '
  clip=/tmp/erabooru-smoke.mp4
  ffmpeg -v error -f lavfi -i testsrc2=size=128x72:rate=5 \
    -t 1 -c:v libx264 -threads 1 "$clip"
  metadata=$(ffprobe -v error -select_streams v:0 \
    -show_entries stream=codec_name,width,height -of csv=p=0 "$clip")
  test "$metadata" = h264,128,72

  ffmpeg -v error -i "$clip" -frames:v 1 -filter_threads 1 \
    -vf "scale=64:64:force_original_aspect_ratio=decrease" \
    -c:v mjpeg -threads 1 /tmp/erabooru-preview.jpg
  test -s /tmp/erabooru-preview.jpg

  ffmpeg -v error -i "$clip" -frames:v 1 -filter_threads 1 \
    -vf "scale=32:32:force_original_aspect_ratio=decrease,pad=32:32:(ow-iw)/2:(oh-ih)/2,setsar=1" \
    -pix_fmt rgb24 -threads 1 -f rawvideo /tmp/erabooru-frame.rgb
  test "$(wc -c </tmp/erabooru-frame.rgb)" -eq 3072
'
echo 'FFmpeg probing, JPEG previews, and RGB frame extraction passed.'

docker network create "$network" >/dev/null
trap 'docker rm -fv "$app" "$database" >/dev/null 2>&1 || true; docker network rm "$network" >/dev/null' EXIT

docker run -d --name "$database" --network "$network" \
  -e POSTGRES_DB=erabooru_test -e POSTGRES_USER=erabooru -e POSTGRES_PASSWORD=erabooru_test \
  pgvector/pgvector:pg16 >/dev/null
for ((attempt=0; attempt<45; attempt++)); do
  if docker exec "$database" pg_isready -q -h 127.0.0.1 -U erabooru -d erabooru_test; then
    break
  fi
  sleep 1
done
if ((attempt == 45)); then
  docker logs "$database"
  exit 1
fi

# A missing model makes startup exercise the real ONNX loader without downloading weights.
model_dir=/tmp/erabooru-smoke-model
docker run -d --name "$app" --network "$network" \
  -e "POSTGRES_DSN=postgres://erabooru:erabooru_test@$database:5432/erabooru_test?sslmode=disable" \
  -e "MODEL_DIR=$model_dir" "$image" >/dev/null
if ! status=$(timeout 60 docker wait "$app"); then
  docker logs "$app"
  exit 1
fi
logs=$(docker logs "$app" 2>&1)
if [[ $status != 1 || $logs != *'failed to inspect ONNX model outputs:'*"$model_dir/vision_model_fp16.onnx"*"File doesn't exist"* ]]; then
  printf '%s\n' "$logs"
  exit 1
fi
echo 'PostgreSQL and ONNX Runtime initialized successfully.'
