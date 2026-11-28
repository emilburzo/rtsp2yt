# rtsp2yt: an RTSP camera to YouTube Live, kept up with the camera's last frame while the camera is down.
# A small Go program supervising Alpine's ffmpeg (with OpenSSL and x264), with tini as PID 1. See README.md.
FROM golang:1.27-alpine3.24 AS build
WORKDIR /src
COPY go.mod *.go ./
# No image without passing unit tests.
RUN go vet ./... && go test ./... && CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /rtsp2yt .

FROM alpine:3.24
# Upgrade first: the base image can lag behind Alpine's repo.
RUN apk upgrade --no-cache && apk add --no-cache ffmpeg font-opensans tini \
 && adduser -D -H -u 1000 -s /sbin/nologin rtsp2yt \
 && install -d -o rtsp2yt -g rtsp2yt /state
COPY --from=build /rtsp2yt /usr/local/bin/rtsp2yt
USER 1000:1000
ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/rtsp2yt"]
