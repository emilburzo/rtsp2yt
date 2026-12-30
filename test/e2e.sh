#!/usr/bin/env bash
# End-to-end test of an rtsp2yt image, run on every build. A fake camera (MediaMTX, RTSP) and a fake YouTube
# (MediaMTX, RTMPS with its own CA), then every kind of failure the relay has to get through on its own.
# Usage: test/e2e.sh IMAGE
set -euo pipefail

IMAGE=${1:?usage: test/e2e.sh IMAGE}
MTX=${MTX_IMAGE:-bluenviron/mediamtx:1.21.4-ffmpeg}
P=rtsp2yt-e2e
NET=172.29.81
KEY=e2e-secret-stream-key
CAM=e2e-secret-camera-path
SLATE_AFTER=30
# The slate's text: two lines, and characters that would mean something to a filtergraph or to drawtext.
TEXT=$'Camera offline: 100% [e2e], it\'s down;\nback soon'
TMP=$(mktemp -d)
T0=$SECONDS

log() { printf '%s [%3ds] %s\n' "$(date -u +%T)" $((SECONDS - T0)) "$*"; }
fail() {
	log "FAIL: $*"
	exit 1
}

cleanup() {
	status=$?
	if [ $status -ne 0 ]; then
		echo "----- relay log"
		docker logs $P-relay 2>&1 | tail -n 60 || true
		echo "----- YouTube log"
		docker logs $P-yt 2>&1 | tail -n 20 || true
	fi
	[ -n "${WATCHER:-}" ] && kill "$WATCHER" 2>/dev/null
	docker rm -f $P-relay $P-pub $P-cam $P-yt $P-tls1 $P-tls2 $P-tls3 >/dev/null 2>&1 || true
	docker network rm $P >/dev/null 2>&1 || true
	docker volume rm $P-state >/dev/null 2>&1 || true
	rm -rf "$TMP"
	exit $status
}
trap cleanup EXIT

# An interrupted run can leave things behind that would change this one: a stale outage on the state volume, say.
docker rm -f $P-relay $P-pub $P-cam $P-yt $P-tls1 $P-tls2 $P-tls3 >/dev/null 2>&1 || true
docker network rm $P >/dev/null 2>&1 || true
docker volume rm $P-state >/dev/null 2>&1 || true

# A certificate for the fake YouTube, "yt", from a CA only the relay is told about.
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=rtsp2yt-e2e-ca -keyout "$TMP/ca.key" -out "$TMP/ca.crt" 2>/dev/null
openssl req -newkey rsa:2048 -nodes -subj /CN=yt -keyout "$TMP/yt.key" -out "$TMP/yt.csr" 2>/dev/null
echo subjectAltName=DNS:yt >"$TMP/ext"
openssl x509 -req -in "$TMP/yt.csr" -CA "$TMP/ca.crt" -CAkey "$TMP/ca.key" -CAcreateserial -days 1 \
	-extfile "$TMP/ext" -out "$TMP/yt.crt" 2>/dev/null
chmod 755 "$TMP"
chmod 644 "$TMP"/*

docker network create --subnet $NET.0/24 $P >/dev/null
mtx() { # NAME IP [docker run options]
	local name=$1 ip=$2
	shift 2
	docker run -d --name "$P-$name" --network $P --ip "$ip" --network-alias "$name" \
		-e MTX_API=yes -e MTX_HLS=no -e MTX_WEBRTC=no -e MTX_SRT=no "$@" "$MTX" >/dev/null
}
mtx cam $NET.10 -e MTX_RTMP=no
mtx yt $NET.20 -e MTX_RTMPENCRYPTION=strict -e MTX_RTMPSERVERKEY=/certs/yt.key \
	-e MTX_RTMPSERVERCERT=/certs/yt.crt -v "$TMP:/certs:ro"
# The camera's picture: a test pattern that changes every frame, H.264 with a keyframe every 2 s.
camera_on() {
	docker rm -f $P-pub >/dev/null 2>&1 || true
	docker run -d --name $P-pub --network $P --entrypoint ffmpeg "$IMAGE" -hide_banner -nostdin -loglevel error \
		-re -f lavfi -i testsrc=size=640x360:rate=25 -c:v libx264 -preset ultrafast -tune zerolatency \
		-profile:v main -pix_fmt yuv420p -g 50 -keyint_min 50 -sc_threshold 0 -b:v 400k \
		-f rtsp -rtsp_transport tcp "rtsp://cam:8554/$CAM" >/dev/null
}
camera_off() { docker rm -f $P-pub >/dev/null; }
relay() { # NAME YOUTUBE_URL [docker run options]
	local name=$1 url=$2
	shift 2
	docker run -d --name "$P-$name" --network $P -v "$TMP:/certs:ro" -e CA_FILE=/certs/ca.crt \
		-e RTSP_URL="rtsp://cam:8554/$CAM" -e YOUTUBE_URL="$url" -e RESTART_DELAY=3 -e RTSP_TIMEOUT=3 \
		-e STALL_TIMEOUT=10 -e SAVE_AFTER=5 -e SLATE_AFTER=$SLATE_AFTER "$@" "$IMAGE" >/dev/null
}
sleep 2
camera_on
relay relay "rtmps://yt:1936/live2/$KEY" -v $P-state:/state -e SLATE_TEXT="$TEXT"

# What YouTube receives: "checksum brightness" of the next keyframe, or nothing within 10 s.
# ffmpeg sometimes prints the brightness of the keyframe after it too: only the first one counts.
frame() {
	local out md5
	out=$(docker exec $P-yt timeout 10 ffmpeg -hide_banner -nostdin -loglevel error -rtsp_transport tcp -skip_frame nokey \
		-i "rtsp://127.0.0.1:8554/live2/${1:-$KEY}" -map 0:v:0 -frames:v 1 \
		-vf signalstats,metadata=print:key=lavfi.signalstats.YAVG:file=- -f md5 - 2>/dev/null) || true
	md5=$(sed -n 's/^MD5=//p' <<<"$out")
	[ -n "$md5" ] && echo "$md5 $(sed -n '/^lavfi.signalstats.YAVG=/{s/.*=\([0-9]*\).*/\1/p;q}' <<<"$out")"
	return 0
}
# Live: two keyframes differ. The slate: two keyframes are the same picture, and not a black one.
live() {
	local a b
	a=$(frame) && b=$(frame) && [ -n "$a" ] && [ -n "$b" ] && [ "${a% *}" != "${b% *}" ]
}
slate() {
	local a b
	a=$(frame) && b=$(frame) && [ -n "$a" ] && [ "$a" = "$b" ] && [ "${a#* }" -gt 30 ]
}
nothing() { [ -z "$(frame)" ]; }
lines() { docker logs $P-relay 2>&1 | wc -l; }
# grep a container's log, from a file: grep -q on a pipe can kill the writer, which pipefail reports as a failure.
logged() { # CONTAINER FROM-LINE GREP-ARGS...
	local c=$1 from=$2
	shift 2
	docker logs "$P-$c" >"$TMP/log" 2>&1
	tail -n +$((from + 1)) "$TMP/log" | grep -q "$@"
}
since() { logged relay "$STEP_LINE" "$@"; }

within() { # SECONDS WHAT CHECK...
	local limit=$1 what=$2 start=$SECONDS
	shift 2
	until "$@"; do
		[ $((SECONDS - start)) -lt "$limit" ] || fail "$what, not within ${limit}s"
		sleep 1
	done
	log "ok: $what (${STEP_START:+$((SECONDS - STEP_START))s after the change, }checked in $((SECONDS - start))s)"
}
step() {
	log "--- $*"
	STEP_START=$SECONDS
	STEP_LINE=$(lines)
}
no_slate_since() { ! since 'slate: starting'; }

# Never two publishers: sample the relay's ffmpeg processes with an FLV output, all along.
(while :; do
	docker exec $P-relay sh -c "ps -o args | grep -c '[-]f flv'" 2>/dev/null || true
	sleep 0.5
done >"$TMP/publishers") &
WATCHER=$!

step "start"
within 60 "YouTube gets the camera" live

step "certificates: an unknown CA, and a hostname the certificate isn't for"
relay tls1 "rtmps://yt:1936/live2/$KEY-1" -e CA_FILE=/etc/ssl/certs/ca-certificates.crt
relay tls2 "rtmps://$NET.20:1936/live2/$KEY-2"
sleep 20
for n in 1 2; do
	logged tls$n 0 'certificate verify failed' || fail "tls$n: no certificate error"
	logged tls$n 0 'streaming' && fail "tls$n published despite the certificate"
	logged tls$n 0 -e "$KEY" -e "$CAM" && fail "tls$n: the stream key or the camera URL is in the log"
	[ -z "$(frame "$KEY-$n")" ] || fail "YouTube got tls$n's stream"
done
docker rm -f $P-tls1 $P-tls2 >/dev/null
log "ok: both refused to publish"
relay tls3 "rtmps://$NET.20:1936/live2/$KEY-3" -e TLS_VERIFY=0 -e CA_FILE=/etc/ssl/certs/ca-certificates.crt
got_tls3() { [ -n "$(frame "$KEY-3")" ]; }
within 40 "with TLS_VERIFY=0, neither matters" got_tls3
docker rm -f $P-tls3 >/dev/null
live || fail "the relay was disturbed"

step "the camera's stream disappears (404) for longer than SLATE_AFTER"
camera_off
within 20 "YouTube gets nothing" nothing
within $((SLATE_AFTER + 30)) "YouTube gets the slate, with the camera's last frame" slate
since 'slate: starting, with the last frame' || fail "the slate isn't the last frame"
since 'draw the text' && fail "the slate has no text"
# The text is in the middle, and the rest is the camera's last picture: the slate against it, PSNR in dB.
psnr() { # CROP
	docker exec $P-relay ffmpeg -hide_banner -nostdin -i /state/frame.h264 -i /dev/shm/rtsp2yt/slate.mp4 \
		-filter_complex "[0:v]crop=$1[a];[1:v]crop=$1[b];[a][b]psnr" -frames:v 1 -f null - 2>&1 |
		sed -n 's/.*average:\([0-9.]*\).*/\1/p'
}
middle=$(psnr iw/4:ih/8:iw*3/8:ih*7/16)
top=$(psnr iw:ih/4:0:0)
awk -v m="$middle" -v t="$top" 'BEGIN { exit !(m != "" && t != "" && m < 20 && t > 35) }' ||
	fail "the slate's middle isn't covered, or the rest isn't the last frame: PSNR $middle dB in the middle, $top dB at the top"
log "ok: the text is in the middle (PSNR $middle dB), the rest is the last frame ($top dB)"

step "the relay is killed during the outage (no SIGTERM)"
docker kill -s KILL $P-relay >/dev/null
docker start $P-relay >/dev/null
within 25 "the slate is back, without another SLATE_AFTER" slate
since 'from before the restart' || fail "the outage start was lost"

step "the relay is restarted during the outage (SIGTERM)"
docker restart -t 10 $P-relay >/dev/null
within 25 "the slate is back, without another SLATE_AFTER" slate

step "the camera comes back"
camera_on
within 30 "YouTube gets the camera" live
since 'camera: back after' || fail "no 'camera: back' in the log"
docker exec $P-relay test ! -e /state/outage || fail "the outage is still on the state volume"

step "the camera refuses connections for a while"
docker stop -t 1 $P-cam >/dev/null
within 20 "YouTube gets nothing" nothing
sleep 5
docker start $P-cam >/dev/null
sleep 1
camera_on
within 30 "YouTube gets the camera" live
no_slate_since || fail "a slate for an outage shorter than SLATE_AFTER"

step "the camera hangs (paused: connected, no data)"
docker pause $P-cam >/dev/null
within 20 "YouTube gets nothing" nothing
sleep 5
docker unpause $P-cam >/dev/null
camera_on
within 30 "YouTube gets the camera" live

step "the camera becomes unreachable"
docker network disconnect $P $P-cam
within 20 "YouTube gets nothing" nothing
sleep 5
docker network connect --ip $NET.10 --alias cam $P $P-cam
camera_on
within 30 "YouTube gets the camera" live
no_slate_since || fail "a slate for an outage shorter than SLATE_AFTER"

step "YouTube refuses connections for a while"
docker stop -t 1 $P-yt >/dev/null
sleep 10
docker start $P-yt >/dev/null
within 40 "YouTube gets the camera" live
no_slate_since || fail "a slate while the camera was up"

step "YouTube hangs (paused: connected, nothing read)"
docker pause $P-yt >/dev/null
# The kernel still acknowledges, so the relay's writes only block once the socket buffers are full: ~30 s over TLS.
within 120 "the relay notices the hang" since 'no progress'
docker unpause $P-yt >/dev/null
within 40 "YouTube gets the camera" live

step "YouTube becomes unreachable"
docker network disconnect $P $P-yt
sleep 15
docker network connect --ip $NET.20 --alias yt $P $P-yt
within 40 "YouTube gets the camera" live
no_slate_since || fail "a slate while the camera was up"

step "checks over the whole run"
kill "$WATCHER"
WATCHER=
most=$(sort -n "$TMP/publishers" | tail -n 1)
[ "${most:-0}" -le 1 ] || fail "$most ffmpeg processes published at once"
log "ok: at most $most publishing ffmpeg at any time ($(wc -l <"$TMP/publishers") samples)"
docker exec $P-relay rtsp2yt health || fail "the health check fails"
log "ok: healthy"
logged relay 0 -e "$KEY" -e "$CAM" && fail "the stream key or the camera URL is in the log"
log "ok: no stream key or camera URL in the log"
[ "$(docker inspect -f '{{.RestartCount}} {{.State.Running}}' $P-relay)" = "0 true" ] || fail "the relay crashed"
log "ok: the relay never exited on its own"
echo "----- relay log"
docker logs $P-relay 2>&1
log "PASS"
