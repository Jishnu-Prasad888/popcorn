# Raspberry Pi

Popcorn targets low-resource ARM64 hardware (Raspberry Pi 4/5, NAS boxes).

## Constraints honored

- Single small binary, embedded frontend — no Node runtime on the device.
- Pure-Go SQLite driver — no CGO, straightforward `GOARCH=arm64` builds.
- Bounded background processing with concurrency limits (later phases).
- SQLite WAL read scaling suits single-process metadata access.

## Recommended OS

Raspberry Pi OS Lite or any 64-bit Linux (arm64). Avoid running the server as
root; use the `popcorn` service user.

## Build for arm64 (from any machine)

```sh
GOOS=linux GOARCH=arm64 go build -o bin/popcorn ./cmd/popcorn
```

Or use the cross-build convenience:

```sh
make docker-buildx
```

## Systemd unit

```ini
[Unit]
Description=Popcorn
After=network.target

[Service]
User=popcorn
Group=popcorn
ExecStart=/usr/local/bin/popcorn
Environment=POPCORN_HTTP_ADDR=:8045
Environment=POPCORN_DATA_DIR=/var/lib/popcorn
Restart=on-failure
# Soft Go heap target, and a hard cap covering ffmpeg too.
Environment=GOMEMLIMIT=512MiB
MemoryMax=75%
OOMPolicy=continue

[Install]
WantedBy=multi-user.target
```

`MemoryMax` needs the memory cgroup, which Raspberry Pi OS leaves off by
default; add `cgroup_enable=memory` to `/boot/firmware/cmdline.txt` and reboot.

Keep the data directory on the same disk layout you will register as a library
so metadata is near the originals (see [storage.md](storage.md)).

## Storage

Use an SSD or USB3-attached disk for libraries; avoid spinning disks as the
primary store for metadata databases if scans are heavy. Indexing runs
incrementally and respects low priority (nice value, I/O limits) in later
phases.
Videos converted for Safari and iOS are written as HLS segments while they are
watched (`POPCORN_HLS_DIR`, at most `POPCORN_HLS_MAX_MB`, 2 GiB by default).
On an SD card, put them in RAM instead, for example
`POPCORN_HLS_DIR=/dev/shm/popcorn-hls` with `POPCORN_HLS_MAX_MB=512`. See
[media.md](media.md#video-playback-and-hls).
