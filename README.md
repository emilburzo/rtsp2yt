# rtsp2yt

Relays an RTSP camera to YouTube Live around the clock, and keeps the broadcast up while the camera is down: after an hour without the camera (by default), it sends the camera's last picture, marked "Camera offline", until the camera comes back, then switches back by itself. One container: ffmpeg, supervised by a small Go program.

```sh
docker run -d --name rtsp2yt --restart unless-stopped \
  -e RTSP_URL='rtsp://user:password@camera:554/stream' \
  -e YOUTUBE_URL='rtmps://a.rtmps.youtube.com/live2/xxxx-xxxx-xxxx-xxxx-xxxx' \
  -v rtsp2yt:/state \
  ghcr.io/emilburzo/rtsp2yt:latest
```

## Why

A YouTube broadcast that gets no data for long enough ends, and the next one gets a new URL: links and embeds now point at a finished video. For a camera where power and network cuts happen, that's a matter of time. [Restreamer](https://github.com/datarhei/restreamer) users have asked for a fallback picture since 2019 ([#96](https://github.com/datarhei/restreamer/issues/96)).

So rtsp2yt always sends something: the camera when it can, the camera's last picture when it can't.

## What it does

- **Relays without re-encoding.** The camera's video is copied as it is. A silent AAC track goes with it, since YouTube expects audio.
- **Recovers on its own, from anything.** Every failure either ends ffmpeg (the camera down or refusing, a 404, YouTube refusing, DNS) or hangs it (a connection that goes quiet). ffmpeg is restarted `RESTART_DELAY` after any exit, forever, and killed after `STALL_TIMEOUT` without progress, which turns a hang into an exit. The camera is given up on after `RTSP_TIMEOUT` without data.
- **Never waits on anything.** One goroutine owns the state, and everything else reaches it as an event: an ffmpeg exit, its progress (read from a pipe), a camera check, a stop signal. A stop is handled at once: the state is saved, then ffmpeg is asked to stop and killed if it hasn't within 5 s.
- **The slate.** Once the camera has been down for `SLATE_AFTER`, it sends the camera's last picture (a black one if it never had one), with `SLATE_TEXT` in the middle so nobody takes it for live, until the camera answers again, then switches back. If the text can't be drawn (no font, say), the slate goes without it, and the log says why. While the slate runs, it checks the camera every `RESTART_DELAY` without publishing. Only one ffmpeg publishes at a time, so YouTube never sees two senders.
- **Cheap.** The relay is a stream copy. The latest keyframe is kept in memory as it passes, copied rather than decoded, which costs no measurable CPU. The slate is a 10.24 s clip built once per outage, text included, then copy-looped. On a Raspberry Pi 4, with a 720p camera: ~5.5% of a core while relaying, nearly all of it ffmpeg's, and ~3% for the slate.
- **Few disk writes.** The state volume is written only when the camera drops, `SAVE_AFTER` into the outage (the last picture, and when the camera went down), and when the container stops. A shorter blip writes nothing. That's enough for a restart in the middle of an outage to keep both the picture and the countdown.
- **Keeps secrets out of the log.** ffmpeg's messages are logged without the URLs, the stream key or the camera's password, and so is the copy of them kept in `$RUN_DIR/ffmpeg.log`.
- **Checks the RTMPS server's certificate and hostname.** ffmpeg doesn't by default.

## Configuration

| Variable | Default | |
|---|---|---|
| `RTSP_URL` | required | The camera, over TCP. |
| `YOUTUBE_URL` | required | `rtmps://a.rtmps.youtube.com/live2/<stream key>`. `rtmp://` works too. |
| `SLATE_AFTER` | `3600` | Seconds without the camera before the slate starts. `0` starts it right away. |
| `SLATE_TEXT` | `Camera offline` | Drawn in the middle of the slate, white in a translucent box, a tenth of the picture's height (smaller if a line is long). Several lines are fine. Empty for none. |
| `RESTART_DELAY` | `15` | Seconds between attempts. |
| `STALL_TIMEOUT` | `30` | Seconds without progress before ffmpeg is killed. |
| `RTSP_TIMEOUT` | `5` | Seconds without data before the camera is given up on. |
| `SAVE_AFTER` | `60` | Seconds into an outage before it's written to the state volume. |
| `STATE_DIR` | `/state` | Persistent: the last picture and the outage's start. |
| `RUN_DIR` | `/dev/shm/rtsp2yt` | In memory: the latest keyframe, ffmpeg's log and progress, the status, the heartbeat. |
| `TLS_VERIFY` | `1` | `0` skips the certificate checks. |
| `CA_FILE` | `/etc/ssl/certs/ca-certificates.crt` | The CAs for the RTMPS server's certificate. |

**Use `a.rtmps.youtube.com`.** Some tools put `a.rtmp.youtube.com` in RTMPS URLs, and that server's certificate is for `*.rtmps.youtube.com`, so verification fails. The relay warns about it when it starts.

## The log

One line per change, for example:

```
2026-11-28 14:38:07 starting: ffmpeg version 8.1.3, slate after 1h00m down
2026-11-28 14:38:13 relay: streaming
2026-11-28 14:38:57 relay: ffmpeg exited with 0: [in#0/rtsp] Failed reading RTSP data: Operation timed out
2026-11-28 14:39:00 camera: down ([tcp] Connection to <url> failed: Connection refused ... Error opening input files: Connection refused)
2026-11-28 15:38:58 slate: starting, with the last frame; the camera has been down for 1h00m
2026-11-28 15:39:02 slate: streaming
2026-11-28 16:12:07 camera: answering again, stopping the slate
2026-11-28 16:12:11 relay: streaming
2026-11-28 16:12:11 camera: back after 1h33m
```

The same failure over and over (YouTube unreachable for hours, say) is logged once every 10 minutes. `$RUN_DIR/status` holds the current state, and `$RUN_DIR/ffmpeg.log` the last ffmpeg run's messages, redacted.

## Running it

- **Docker:** as above. `/dev/shm` is in memory both in Docker and in Kubernetes.
- **Kubernetes:** one replica with `strategy: Recreate`, so there are never two publishers. Mount a small volume at `/state`, writable by uid 1000 (the image's user is numeric, so `runAsNonRoot` works), and use the health check as the liveness probe:

  ```yaml
  livenessProbe:
    exec:
      command: [rtsp2yt, health]
    periodSeconds: 30
  ```

  `rtsp2yt health` fails once the main loop hasn't run for 60 s.

## Tested

Unit tests run in every image build. They play the state machine through camera and YouTube outages on a fake clock (an hour to the second, a hang, a restart in the middle of an outage, YouTube down for hours, with two publishers at once failing the test), and the process handling against a stand-in ffmpeg (progress, exit codes, a publisher that ignores SIGTERM, a camera check that hangs).

Then [`test/e2e.sh`](test/e2e.sh) runs against a fake camera and a fake YouTube (MediaMTX: RTSP in, and RTMPS out with a CA of its own). Nothing is published unless all of these pass:

- An unknown CA and a wrong hostname are both refused.
- The camera's stream disappears for longer than `SLATE_AFTER`: the slate starts, with the camera's last picture, and the text in the middle (two lines, with characters that mean something to ffmpeg's filters).
- The relay is killed (no SIGTERM), then restarted (SIGTERM), during that outage: the slate comes back without another `SLATE_AFTER`.
- The camera comes back, and the relay takes over.
- The camera refuses connections, hangs (connected, no data), and becomes unreachable.
- YouTube refuses connections, hangs (connected, reading nothing), and becomes unreachable.
- Throughout: at most one ffmpeg publishing, no stream key or camera URL in the log, and the relay never crashes.

## YouTube notes

- There's no documented limit on how long a broadcast survives without data. A scheduled broadcast with auto-stop off was seen to stay live through 5¾ hours of it, so the default `SLATE_AFTER` of an hour stays well inside that.
- The slate has the camera's resolution, at 25 fps, as H.264 with a keyframe every 2 s. For a still picture that's a few hundred kbit/s.

## The image

- Alpine Linux 3.24, Alpine's ffmpeg, Open Sans for the slate's text, tini, and one static Go binary built from Go's standard library alone. For `linux/amd64` and `linux/arm64`. Runs as uid 1000.
- Built and tested on every push to `main`. Tags: the build number (`:12`) and `latest`. Pin a build number.
- Dependabot proposes new Alpine releases, and their PRs run the same test. To pick up Alpine's fixes without a commit, run the workflow by hand.

## Development

- `go test ./...` needs Go 1.27 and a `/bin/sh` (the stand-in ffmpeg is a shell script).
- `test/e2e.sh IMAGE` needs Docker, and takes about 7 minutes.
