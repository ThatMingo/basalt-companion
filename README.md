# Basalt Companion (`basalt-companion`)

A calm, single-binary Linux web control plane for [Basalt-Ada](https://github.com/KurrynDev13/Basalt-Ada). One static Go binary (`CGO_ENABLED=0`) embeds the entire frontend with no runtime Node or external daemon dependencies.

> **Controls perform real actions.** Refreshing reads live status and `.basalt` headers without ever triggering a model load.

## Features

- **Models & Storage Library:** Pure-Go `BASALTMF` (v2/v3) header scanner (including multi-part packs), live `/v1/models` state, load/unload/sleep/wake and `POST /v1/trim` actions, NVMe conversation cache breakdown (`~/.cache/basalt/<hash>`) with orphaned cache visibility and 2-step previewed cleanup, and safe pack deletion with config-reference warnings and exact file-path confirmation.
- **Download & Pack Studio:** Detached Hugging Face `.basalt` downloads via `uv tool run --from huggingface-hub hf download`, on-demand shallow clone of `KurrynDev13/Basalt-Ada` for `tools/convert/convert.py`, visual GGUF conversion wizard (multi-part shard grouping, companion n-gram GGUFs via repeated `--gguf`, `--sections-from` picker, `--compat-bf16`, `--ple-q`), mandatory `--dry-run` disk-space check before writing, streamed SSE logs, cancellation, and temp/partial cleanup.
- **Visual `basalt_config.json` (v2) Editor & Preflight:** Form editor + Raw JSON toggle preserving advanced/unknown fields, subtle sulfur badge when lossy speed flags (`relaxed-drafting`, `route-tail-skip`, or positive/`"auto"` `answer-room`) are active (`answer-room: 0` disables the cutoff and is not flagged), mandatory `bin/basalt config check --json` + `bin/basalt doctor --json --config <candidate>` preflight before saving, atomic `.bak` backups, and 1-click restore.
- **Version Manager & Engine Lifecycle:** Manual/cached `KurrynDev13/Basalt-Ada` release checks (never run on routine refreshes), safe tarball extraction with SHA-256 verification when published, `uv sync --locked` + `bin/basalt doctor` gate before atomically flipping the `current` symlink, 1-click rollback to kept previous versions, 2-step previewed deletion of non-active versions (and leftover release tarballs, never allowing deletion of the active `current` version), live SSE log tailing, and pluggable adapters (`systemd-system`, `systemd-user`, `managed`).
- **Calm Hardware & Health Strip:** Decoupled, parallel probes for GPU (`nvidia-smi`), RAM (`/proc/meminfo`), and storage/NVMe cache sizing so overview refreshes stay instant, plus a quick link to Basalt-Ada's own `:8080` console whenever `server.no-ui` is not enabled.

## Build

Requires Go 1.26.2 or newer.

```sh
go test -race -v ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o basalt-companion .
```

## Quick Start

Run as the **unprivileged user** who owns your Basalt-Ada installation (`basalt-companion` refuses to run as root).

1. Create a private Argon2id password hash (`umask 077`, 10–1024 characters):

```bash
umask 077
mkdir -p ~/.config/basalt-companion
IFS= read -rs -p 'New password: ' pass && printf '\n'
IFS= read -rs -p 'Repeat password: ' again && printf '\n'
[[ "$pass" == "$again" ]] && printf '%s' "$pass" | ./basalt-companion hash > ~/.config/basalt-companion/password.hash.new \
  && mv ~/.config/basalt-companion/password.hash.new ~/.config/basalt-companion/password.hash
unset pass again
```

2. Run locally on loopback (`127.0.0.1:8055`):

```sh
./basalt-companion \
  -password ~/.config/basalt-companion/password.hash \
  -install-root ~/basalt \
  -config ~/basalt/basalt_config.json
```

If Basalt-Ada runs with `--api-key-file`, pass `-basalt-api-key-file ~/basalt/api-key`. When `-basalt-url` is omitted, Companion derives the target host and port automatically from `basalt_config.json`.

### CLI Flags

| Flag | Default | Description |
| --- | --- | --- |
| `-listen` | `127.0.0.1:8055` | Listen `IP:PORT` |
| `-private-http` | `false` | Allow plain HTTP from loopback and RFC1918/ULA private IPs only (rejects public IPs with 403) |
| `-cert`, `-key` | `""` | TLS certificate and key pair for direct HTTPS |
| `-password` | `password.hash` | Path to Argon2id password hash (`0600` recommended) |
| `-install-root` | `~/basalt` | Directory holding `current` symlink and `basalt-v*-linux-x64` release folders |
| `-config` | `<install-root>/basalt_config.json` | Path to Basalt-Ada v2 config file |
| `-models-dir` | inferred from config | Override local `.basalt` models directory |
| `-basalt-url` | derived from config | Override Basalt-Ada HTTP endpoint |
| `-basalt-api-key-file` | `""` | Optional `0600` file containing Basalt-Ada's `--api-key-file` token |
| `-adapter` | `auto` | Engine lifecycle adapter: `auto`, `systemd-system`, `systemd-user`, or `managed` |
| `-service` | `basalt.service` | Systemd unit name when using a systemd adapter |
| `-state-dir` | `~/.local/state/basalt-companion` | Directory for on-demand Basalt-Ada converter clone and temp staging |

## Remote Access & Security Model

- **Loopback + SSH tunnel (default):** Leave `-listen 127.0.0.1:8055` and forward `ssh -N -L 8055:127.0.0.1:8055 USER@HOST`.
- **Trusted LAN / WireGuard HTTP:** Pass `-listen 0.0.0.0:8055 -private-http`. Requests from non-private, non-loopback IPs receive `403 Forbidden`. Keep the port off the public internet.
- **Direct HTTPS:** Pass `-listen 0.0.0.0:8055 -cert fullchain.pem -key privkey.pem`.
- **Sessions:** Default sessions expire after 8 hours; checking **Remember this browser** extends the deadline to 30 days. Signing out, signing in from another browser, or restarting Companion invalidates the active session.

## Systemd Installation

Choose **either** the user service **or** the system service (not both).

### User service (recommended)

Install the binary to `~/.local/bin/basalt-companion` and copy [systemd/user/basalt-companion.service](systemd/user/basalt-companion.service) to `~/.config/systemd/user/`:

```sh
systemctl --user daemon-reload
systemctl --user enable --now basalt-companion.service
loginctl enable-linger "$USER"   # start at boot without interactive login
```

### System service

Adapt the placeholder `User=basalt` and paths in [systemd/system/basalt-companion.service](systemd/system/basalt-companion.service) and install it under `/etc/systemd/system/`:

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now basalt-companion.service
```

### Polkit Rule for System `basalt.service` Control

Because `basalt-companion` runs unprivileged, starting, stopping, or restarting a **system** `basalt.service` via non-interactive `systemctl --no-ask-password` requires a narrow polkit rule. Create `/etc/polkit-1/rules.d/50-basalt-companion.rules` (replacing `basalt` with the Linux username running Companion):

```javascript
polkit.addRule(function(action, subject) {
  if (action.id == "org.freedesktop.systemd1.manage-units" &&
      action.lookup("unit") == "basalt.service" &&
      subject.user == "basalt") {
    return polkit.Result.YES;
  }
});
```

Then reload polkit (or let polkitd pick up the rule automatically) and verify with `systemctl --no-ask-password status basalt.service`.
