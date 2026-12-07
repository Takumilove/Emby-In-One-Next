# Emby-In-One-Next

<div align="center">

A multi-Emby aggregation gateway that exposes multiple Emby servers through a single client endpoint

[![Release](https://img.shields.io/github/v/release/Takumilove/Emby-In-One-Next?color=brightgreen&label=Release&logo=github)](https://github.com/Takumilove/Emby-In-One-Next/releases)
[![Stars](https://img.shields.io/github/stars/Takumilove/Emby-In-One-Next?color=yellow&label=Stars&logo=github)](https://github.com/Takumilove/Emby-In-One-Next/stargazers)
[![Go Version](https://img.shields.io/badge/Go-1.23+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![Docker](https://img.shields.io/badge/Docker-Ready-2496ED?logo=docker&logoColor=white)](https://www.docker.com/)
[![License: GPL v3](https://img.shields.io/badge/License-GPL%20v3-blue.svg)](LICENSE)
[![Platform](https://img.shields.io/badge/Platform-Linux%20%7C%20amd64%20%7C%20arm64%20%7C%20armv7-lightgrey)]()

[Quick Start](#quick-start) • [Features](#features) • [Configuration](#configuration) • [Operations & Troubleshooting](#operations--troubleshooting) • [Changelog](Update.md) • [中文文档](README.md)

</div>

---

## Background & Acknowledgements

**Emby-In-One-Next** is an independently maintained fork of [ArizeSky/Emby-In-One](https://github.com/ArizeSky/Emby-In-One) (originally created by [@chen3861229](https://github.com/chen3861229)), following its own `V1.0.0+` release line. It focuses on cross-server aggregation stability, third-party Emby client routing compatibility, per-user concurrency controls, and direct/netdisk playback handling.

Thanks to [@chen3861229](https://github.com/chen3861229) for the original architecture and to [@ssabv](https://github.com/ssabv) for contributions to 302 direct stream pass-through, paged scanning, and image redirect handling. Licensed under [GPL-3.0](LICENSE).

---

## Features

### Cross-Server Aggregation & Playback
- **Library Merging & Deduplication**: Consolidates libraries, search results, and latest additions across multiple upstream Emby servers. Identical items across nodes are merged into a single entry with multi-version `MediaSources`, selecting metadata in order of `priorityMetadata > Chinese > summary length > upstream order`.
- **Resume & NextUp**: Aggregates home `Resume` items across servers and backfills missing `RunTimeTicks`, `SeriesName`, and `PlayedPercentage`. When non-admin upstream accounts return `403` on `/Items`, requests automatically fall back to `/Users/{userId}/Items` with bounded per-item concurrent lookups and a 60-second static metadata cache. Also aggregates cross-server `NextUp` episodes.
- **Tag-Aware Image Routing & 404 Fallback**: Tracks `(virtualID, imageTag)` to upstream server mappings so image requests hit the originating node directly, falling back across authorized online replicas on `404` and disabling caching for non-`2xx` responses.
- **Stream Dispatch & Paged Scanning**: Supports proxy streaming (`proxy`), client redirection (`redirect`), and netdisk/STRM 302 pass-through (`directRedirect`); supports primary/fallback `streamingUrls` per upstream; supports `pagedScan` (200 items per batch) for upstreams that reject large `Limit` queries.

### Multi-User & Access Control
- **Isolated Sub-Users**: Create local sub-users on the gateway without adding accounts upstream. Playback progress, played flags, and favorites are persisted per user in local SQLite (`mappings.db`).
- **Server Grants & Library Hiding**: Restrict which upstream servers each sub-user can access. Supports a global default hidden-library baseline overlaid with per-user hidden libraries.
- **Concurrency Limits**: Enforce per-user concurrent device limits (`max_concurrent`, default `1`, `0` for unlimited) and per-upstream `maxConcurrent` caps.

### Admin Panel & Operations
- **Self-Hosted Web Admin**: Embedded Vue 3 + Tailwind CSS dashboard (zero external CDN dependencies) for upstream management, user permissions, home library visibility, live active-session monitoring, and kicking sessions.
- **Interactive SSH CLI**: Manage service lifecycle, upgrades, admin credentials, sub-users, and logs via `emby-in-one-next` (or `emby-in-one`).
- **Migration & Security Defaults**: The installer automatically migrates existing `/opt/emby-in-one` configs and data; runs as non-root (`UID 1000`) by default, hashes admin passwords with salted scrypt, and includes login rate limiting and SSRF checks.

### Client Compatibility
- Tested with official Emby clients (Web, Android TV, iOS, macOS, Windows) as well as Hills Lite, Infuse, Yamby, AfuseKt, VidHub, and SenPlayer.
- Provides bidirectional `/Users/{userId}/...` and top-level routes (`Resume`, `NextUp`, `PlaybackInfo`, `Episodes`, `Seasons`, `Similar`, `ThemeMedia`, `Search/Hints`), case-insensitive path normalization, JSON/form/query auth, and fallback recovery for malformed client stream paths.

> [!NOTE]
> **Windows Hills Lite `401` (`load fail`) in Direct/Redirect Mode**: Caused by the embedded `mpv` forwarding the local gateway token across a `302` redirect. Install the 8-line `mpv` Lua hook via [tools/hills-lite-fix/](tools/hills-lite-fix/) or see [Windows Hills Lite `401` (`load fail`) in Direct/Redirect Mode](#windows-hills-lite-401-load-fail-in-directredirect-mode).

---

## Preview

<div align="center">

![Client Home Continue Watching](docs/images/preview-1.png)
*Client Home: Cross-server Resume and NextUp aggregation (shown in Hills Lite)*

<br/>

![Episode Merging & MediaSources](docs/images/preview-2.png)
*Item Details: Aggregated seasons/episodes and multi-version MediaSources*

<br/>

![Admin User Management](docs/images/preview-3.png)
*Web Admin: Multi-user management and per-server access control*

<br/>

![Library Visibility Management](docs/images/preview-4.png)
*Web Admin: Home library visibility configuration*

</div>

---

## Quick Start

### Method 1: Release Installer Script (Recommended)

Supports mainstream Linux distributions (Debian, Ubuntu, CentOS, AlmaLinux, etc.):

```bash
curl -fsSL -o release-install.sh https://raw.githubusercontent.com/Takumilove/Emby-In-One-Next/main/release-install.sh
sudo bash release-install.sh
```

The script automatically:
- Detects CPU architecture (`amd64`, `arm64`, `armv7`, `mips`, `mipsle`, `riscv64`) and downloads the matching static binary;
- Initializes `/opt/emby-in-one-next` (migrating `/opt/emby-in-one` if present);
- Generates and hashes a random admin password;
- Registers and starts `emby-in-one-next.service`;
- Installs the `emby-in-one-next` CLI and `emby-in-one` symlink.

### Method 2: Docker Compose

1. Create directories and set ownership (container runs as UID 1000):
```bash
mkdir -p /opt/emby-in-one-next/{config,data}
chown -R 1000:1000 /opt/emby-in-one-next/config /opt/emby-in-one-next/data
cd /opt/emby-in-one-next
```

2. Create `docker-compose.yml`:
```yaml
services:
  emby-in-one-next:
    image: ghcr.io/takumilove/emby-in-one-next:latest
    container_name: emby-in-one-next
    user: "1000:1000"
    ports:
      - "8096:8096"
    volumes:
      - ./config:/app/config
      - ./data:/app/data
    restart: unless-stopped
    security_opt:
      - no-new-privileges:true
    logging:
      driver: json-file
      options:
        max-size: "10m"
        max-file: "3"
```

3. Start the container:
```bash
docker compose up -d
```

### Method 3: Build from Source

Requires Go 1.23+ and a C toolchain (for SQLite CGO):

```bash
git clone https://github.com/Takumilove/Emby-In-One-Next.git
cd Emby-In-One-Next
mkdir -p config data
go run ./cmd/emby-in-one-next
```

### Endpoints & Default Credentials

- **Emby Client URL**: `http://<SERVER_IP>:8096`
- **Web Admin Panel**: `http://<SERVER_IP>:8096/admin`
- **Default Admin Username**: `admin`
- **Initial Password**: Printed at the end of the installer run, or auto-generated on first manual startup. Use the SSH menu to reset it anytime.

---

## CLI Management

Run the interactive terminal menu with:

```bash
emby-in-one-next
# or legacy alias:
emby-in-one
```

Available operations include starting/stopping/restarting the service (systemd or Docker Compose), upgrading to the latest Release, resetting admin credentials, adding/removing sub-users, tailing the last 50 log lines, and uninstalling with optional data retention.

---

## Configuration

The configuration file is located at `config/config.yaml`. Most changes saved in the Web Admin take effect without restarting.

```yaml
# dataDir: "/opt/emby-in-one-next/data"    # Runtime data directory (top-level key)

server:
  port: 8096
  name: "Emby-In-One-Next"
  # id: Auto-generated on first run; do not edit manually
  # trustProxy: true        # Set to true behind Nginx / Caddy / Cloudflare

admin:
  username: "admin"
  password: "your-strong-password"    # Hashed with scrypt on first startup

playback:
  mode: "proxy"          # Global default mode: "proxy" or "redirect"

timeouts:
  api: 30000                  # Per-request upstream API timeout (ms)
  global: 15000               # Total aggregation deadline (ms)
  login: 30000                # Upstream login timeout (ms)
  healthCheck: 30000          # Health check timeout (ms)
  healthInterval: 60000       # Health check interval (ms)
  searchGracePeriod: 3000     # Search fan-out grace period (ms), 0 disables
  metadataGracePeriod: 3000   # Multi-instance metadata grace period (ms), 0 disables
  latestGracePeriod: 0        # "Latest" grace period (ms), 0 waits for all nodes

proxies: []
  # - id: "proxy-hk"
  #   name: "HK Proxy"
  #   url: "http://user:pass@ip:port"

upstream:
  - name: "Primary Server"
    url: "https://emby.example.com"
    username: "user"
    password: "pass"
    # Or use API Key:
    # apiKey: "your-api-key"
    playbackMode: "proxy"                      # proxy | redirect
    spoofClient: "none"                        # none | passthrough | infuse | custom
    streamingUrls:                             # Streaming base URLs ([0] primary, [1:] fallbacks)
      - "https://cdn.example.com"
      - "https://backup.example.com"
    followRedirects: true                      # Follow upstream 302 redirects
    directRedirect: true                       # Pass through netdisk/STRM 302 direct links
    pagedScan: false                           # Scan in 200-item batches to avoid 400 errors
    maxConcurrent: 3                           # Max concurrent streams on this upstream (0 = unlimited)
    priorityMetadata: false                    # Prefer metadata from this node on merge conflict
```

---

## Multi-User Roles

| Role | Access Scope | Watch History & Progress |
| :--- | :--- | :--- |
| **Admin (`admin`)** | Access to all configured upstreams, Web Admin, and admin APIs | Synced with the upstream account |
| **Sub-User (`user`)** | Restricted to assigned upstream servers; blocked from admin APIs | Stored locally in SQLite (`mappings.db`), isolated from upstream |

- **Isolated State**: Sub-user progress, played flags, and favorites are persisted locally without modifying the shared upstream account.
- **Home Library Visibility**: The global hidden-library baseline applies to all accounts, and sub-users combine it with their own per-user hidden selections.

---

## Operations & Troubleshooting

### Reverse Proxy (`trustProxy`)
When running behind Nginx, Caddy, or Cloudflare, set `server.trustProxy: true` and configure your proxy to **overwrite** (not append) client IP headers so login rate limiting cannot be spoofed:

```nginx
proxy_set_header X-Real-IP $remote_addr;
proxy_set_header X-Forwarded-For $remote_addr;
```

### Logs
- Logs are written to `data/emby-in-one-next.log` (10 MB per file, 3 rotated backups).
- Tail logs via SSH menu option `10` or download/clear them in the Web Admin "System Logs" tab.

### Windows Hills Lite `401` (`load fail`) in Direct/Redirect Mode
Some versions of **Hills Lite** pass the gateway's local `X-Emby-Token` header into the embedded `mpv` player even after following a `302` redirect to an upstream server, causing the upstream to reject playback with `401 Unauthorized`.

You can work around this with an 8-line `mpv` Lua hook that clears `http-header-fields` when the target URL contains an upstream `api_key=`. You can use the scripts in [tools/hills-lite-fix/](tools/hills-lite-fix/) (`install.bat` / `install.ps1` to install, `uninstall.bat` / `uninstall.ps1` to remove), or place the file manually:

1. Open `%LOCALAPPDATA%\Packages` and navigate into `Mountains.HillsLite_*`:
   ```text
   LocalCache\Roaming\com.mountains\Hills\mpv\scripts
   ```
   (Create the `scripts` folder if it does not exist.)
2. Save the following as `fix_emby_token.lua`:
   ```lua
   mp.add_hook("on_load", 10, function()
       local path = mp.get_property("path", "")
       if path and path:find("api_key=") then
           mp.set_property("http-header-fields", "")
       end
   end)
   ```
3. Fully quit and relaunch Hills Lite.

---

## Project Layout

```text
Emby-In-One-Next/
├── cmd/emby-in-one-next/                   # Application entrypoint
├── internal/backend/                       # Core gateway implementation
│   ├── routes.go                           # Route registration and path normalization
│   ├── media.go                            # Aggregation, deduplication, and metadata priority
│   ├── media_resume.go                     # Cross-server Resume, fallback, and short cache
│   ├── media_nextup.go                     # Cross-server NextUp aggregation
│   ├── media_playback.go                   # PlaybackInfo proxy and multi-source merging
│   ├── library_image.go                    # Tag-aware image routing and 404 fallback
│   ├── streamproxy.go                      # Stream proxy, 302 pass-through, and HLS rewrite
│   ├── playback_limiter.go                 # Active session tracking and user concurrency limit
│   ├── handlers_admin_home_libraries.go    # Global and per-user home library visibility APIs
│   ├── idstore.go                          # SQLite virtual ID and image tag mappings
│   ├── watch_store.go                      # Per-user isolated watch history store
│   ├── identity.go                         # Client identity detection and passthrough
│   ├── ssrf.go                             # SSRF defense and DNS rebinding check
│   └── logger.go                           # Rotating structured logger
├── public/                                 # Embedded Web Admin (Vue 3 + Tailwind CSS)
├── tools/hills-lite-fix/                   # Plain-text Windows Hills Lite 401 workaround scripts
├── Dockerfile                              # Multi-stage container build
├── docker-compose.yml                      # Docker Compose configuration
├── install.sh                              # Source build installer
├── release-install.sh                      # Precompiled binary installer
└── emby-in-one-next-cli.sh                 # Interactive SSH management menu
```

---

## Changelog

See [Update.md](Update.md) for the full release history.

## Star History

[![Star History Chart](https://api.star-history.com/svg?repos=Takumilove/Emby-In-One-Next&type=Date)](https://star-history.com/#Takumilove/Emby-In-One-Next&Date)

## Disclaimer

This project is intended for personal learning and self-hosted media library aggregation. Please comply with upstream terms of service and applicable local laws. Users assume responsibility for any upstream account risks.

## License

Licensed under the [GNU General Public License v3.0 (GPL-3.0)](LICENSE).
