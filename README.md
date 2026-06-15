# tlsstall

A minimal OCI registry that deliberately stalls mid-transfer during layer downloads. Built to reproduce the TLS/TCP stall behavior described in [skopeo#2878](https://github.com/containers/skopeo/issues/2878).

## What it does

The server serves a valid OCI image (`test/stall:latest`) with a single ~3MB layer. When a client pulls the layer blob, the server streams 76% of the data (configurable), then **blocks forever** — the HTTP handler never returns and TCP keepalives keep the connection alive. This simulates the CDN stall behavior observed in production.

Manifests, configs, and HEAD requests are served normally.

## Build

```sh
go build -o tlsstall .
```

## Usage

```sh
./tlsstall [-port 5111] [-stall-pct 0.76]
```

| Flag | Default | Description |
|------|---------|-------------|
| `-port` | `5111` | Port to listen on |
| `-stall-pct` | `0.76` | Fraction of the layer to send before stalling (0.0–1.0) |

## Test

```sh
# Start the server
./tlsstall

# In another terminal, pull with skopeo
skopeo copy --src-tls-verify=false docker://localhost:5111/test/stall:latest dir:/tmp/stall-output
```

The pull will hang after receiving ~76% of the layer. Check TCP state with:

```sh
ss -tnpi | grep 5111
```
