#!/bin/sh
# Stand-in for whisper-cli: fake-transcribe.sh <in.wav> <out>. Writes <out>.vtt, and
# fails unless the input is the 16 kHz mono WAV the processor is meant to produce.
set -e
in="$1"
out="$2"
info=$(ffprobe -v error -show_entries stream=sample_rate,channels -of csv=p=0 "$in")
[ "$info" = "16000,1" ] || { echo "unexpected audio format: $info" >&2; exit 1; }
cat > "$out.vtt" <<VTT
WEBVTT

00:00:00.000 --> 00:00:01.200
Here is the <b>login</b> flow.

00:00:01.200 --> 00:00:02.500
Clicking submit validates the password.
VTT
