# Deployment

Recommended production deployment for the current phase. For first-time
installations (downloading the binary, systemd service, upgrades) see
[installation.md](installation.md).

## Minimum viable deployment

```sh
make build          # or download a release binary — see installation.md
./bin/popcorn
```

The server binds to `127.0.0.1:8045` by default. For access beyond localhost,
expose it through a reverse proxy; the server is designed to be deployed
**behind a TLS reverse proxy** (Caddy, nginx, Traefik, or a cloud load balancer)
rather than terminating TLS itself.

## Reverse proxy sample (Caddy)

```text
popcorn.example.com {
    reverse_proxy 127.0.0.1:8045
}
```

Caddy obtains certificates automatically once the domain resolves.

## Reverse proxy sample (nginx)

```nginx
server {
    listen 443 ssl;
    server_name popcorn.example.com;

    ssl_certificate     /etc/ssl/popcorn.example.com/fullchain.pem;
    ssl_certificate_key /etc/ssl/popcorn.example.com/privkey.pem;

    client_max_body_size 100M;

    location / {
        proxy_pass http://127.0.0.1:8045;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto https;
    }
}
```

Popcorn believes `X-Forwarded-For` (used to rate limit sign-ins per client)
only from a proxy on the same machine. If the proxy runs elsewhere, including in
another container, set `POPCORN_TRUSTED_PROXIES` to its address or CIDR range;
otherwise all its users share one login budget.

Set `client_max_body_size` to at least your largest expected upload (the server
default upload cap is 2 GiB; tune `POPCORN_MAX_UPLOAD_BYTES` to match).

## Probes

- `GET /api/v1/health` — liveness: is the process alive? Returns 200 even when
  the database is down (body says `degraded`) so orchestrators do not restart a
  server that can still recover. Suitable for container `HEALTHCHECK`.
- `GET /api/v1/ready` — readiness: should traffic be routed here? 200 only when
  started, database reachable, and not draining; 503 during startup, database
  failure, and graceful shutdown. Use this for load-balancer and
  orchestrator routing decisions.
- `GET /api/v1/metrics` — Prometheus-text metrics; see [installation.md](installation.md).

## Notes

- The default `127.0.0.1` bind is intentional. Deploy behind a reverse proxy
  that terminates TLS; authentication (built-in accounts) protects the API, but
  credentials should never travel over plain HTTP.
- Preserve the data directory (`POPCORN_DATA_DIR`) across upgrades — it holds the
  server database, which is migrated automatically on startup. Never run two
  server processes against the same data directory.
- For Docker, see [docker.md](docker.md). Raspberry Pi specifics in
  [raspberry-pi.md](raspberry-pi.md). OS-level hardening in
  [security.md](security.md).