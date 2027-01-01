# Basalt Companion (`basalt-companion`)

A lean, single-binary LAN web control plane for [Basalt-Ada](https://github.com/KurrynDev13/Basalt-Ada). Pure Go standard library (`CGO_ENABLED=0`), zero external dependencies, embedded UI, and zero source code or build tools needed on your GPU server.

Designed for trusted home LAN / WireGuard setups—no passwords, login screens, or TLS boilerplate.

## Install on Your Basalt-Ada Server

```sh
curl -fsSL https://raw.githubusercontent.com/ThatMingo/basalt-companion/main/install.sh | sh
```

That downloads the verified Linux binary to `~/.local/bin/basalt-companion`, auto-discovers `~/basalt`, `basalt_config.json`, `api-key`, and `basalt.service`, and enables the user systemd service on port `:8055`.

If your `basalt.service` is a **system** service (`/etc/systemd/system/basalt.service`), `basalt-companion install` prints the exact one-command polkit rule to allow starting/stopping/restarting it without sudo prompts.

## Update & Uninstall

```sh
basalt-companion update      # or click "Update & Restart" in the Engine tab
basalt-companion uninstall   # stops & removes the service and binary
```

## Features

- **Models & Storage:** Pure-Go `BASALTMF` (v2/v3) scanner, live `/v1/status` model state + last-request tok/s & draft acceptance, live load `%` progress, load/unload/sleep/wake/trim, inline per-model NVMe conversation cache capacity bars (against `conversation-cache-disk-mib`), safe cache clearing (live RAM + NVMe via Basalt-Ada `POST /v1/cache/clear` for loaded models, `conversations/` disk clear preserving `engine.log` for unloaded packs, plus automatic orphaned cache detection), 1-click **Add to Config**, and model deletion with optional cache removal.
- **Download & Pack Studio:** Hugging Face `.basalt` and `.gguf` downloads via `uv tool run hf download` with `.cache/huggingface` cleanup, automatic reuse of bundled `current/tools/convert/convert.py` (or existing `~/basalt/repo` / sparse `tools/` sync), GGUF conversion wizard with mandatory `--dry-run` disk verification, and live SSE job logs.
- **Config v2 Editor & Preflight:** Clean Basic + Advanced Form view and Raw JSONC editor preserving all extra fields, lossy speed-flag badge (`answer-room: 0` is lossless and not flagged), mandatory `bin/basalt config check` + `bin/basalt doctor` validation before saving, atomic `.bak` backups, and 1-click restore.
- **Engine, Releases & Self-Update:** `systemd` start/stop/restart, live `journalctl` streaming with search, `Warn/Err` filter, and yellow/red warning/error highlighting, staged Basalt-Ada GitHub release installs (`uv sync --locked` + `doctor` gate + atomic `current` symlink flip + 1-click rollback + delete old versions), and 1-click Companion self-update.

## Optional CLI Flags

Everything is auto-discovered from `basalt.service` and `~/basalt`, but you can override any path:

```sh
basalt-companion serve \
  -listen :8055 \
  -install-root ~/basalt \
  -config ~/basalt/basalt_config.json \
  -api-key-file ~/basalt/api-key \
  -service basalt.service
```

## Building from Source (Dev Machine)

```sh
go test -race ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w -X main.version=dev" -o basalt-companion .
```
