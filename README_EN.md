<p align="center">
  <img src="docs/screenshots/amkr-route.svg" width="100%" alt="AMKR · Auto Model Key Router — daily → north / main, north / backup, south / main">
</p>

<h1 align="center">One model name, multiple upstreams</h1>

<p align="center">Change providers or rotate keys. Your client still requests <code>daily</code>.</p>

<p align="center">
  <a href="https://github.com/Sparrived/auto-model-key-router/releases/latest"><img alt="GitHub Release" src="https://img.shields.io/github/v/release/Sparrived/auto-model-key-router?style=flat-square&amp;color=a34f3d&amp;label=AMKR"></a>
  <a href="https://github.com/Sparrived/auto-model-key-router/actions/workflows/ci.yml"><img alt="CI" src="https://img.shields.io/github/actions/workflow/status/Sparrived/auto-model-key-router/ci.yml?style=flat-square&amp;label=CI"></a>
  <a href="go.mod"><img alt="Go" src="https://img.shields.io/github/go-mod/go-version/Sparrived/auto-model-key-router?style=flat-square&amp;color=426961"></a>
  <a href="LICENSE"><img alt="MIT" src="https://img.shields.io/badge/license-MIT-69544a?style=flat-square"></a>
</p>

<p align="center">
  <a href="README.md">简体中文</a> · <b>English</b>　 /　 <a href="#install">Install</a> · <a href="#first-request">First request</a> · <a href="#routing">Routing</a> · <a href="#docs">Docs</a>
</p>

**Auto Model Key Router** is a local model gateway written in Go. A single binary serves the HTTP proxy and web console. Point an OpenAI-compatible client at `http://127.0.0.1:8000/v1`, then manage credentials, adjust routes and inspect usage and costs in the console.

![Model routing: three targets for daily in priority order](docs/screenshots/model-routes.png)

<p align="center"><sub>Current console with demo data. The screenshot shows three targets; you only need one to start.</sub></p>

## Install

Download a [release](https://github.com/Sparrived/auto-model-key-router/releases/latest) for Windows, macOS or Linux (amd64 or arm64). Rename it to `amkr` or `amkr.exe`, run `chmod +x amkr` on macOS or Linux, and put it on your `PATH`. Alternatively, choose an option below.

<details>
<summary><b>安装脚本 · Install scripts</b> · Windows / macOS / Linux</summary>

The scripts verify SHA-256 checksums. Review the [PowerShell](scripts/install.ps1) or [shell](scripts/install.sh) script first. Follow the printed PATH instructions or reopen your terminal.

**Windows · PowerShell**

```powershell
irm https://raw.githubusercontent.com/Sparrived/auto-model-key-router/master/scripts/install.ps1 -OutFile "$env:TEMP\amkr-install.ps1"
& "$env:TEMP\amkr-install.ps1"
```

**macOS / Linux**

```sh
curl -fsSL https://raw.githubusercontent.com/Sparrived/auto-model-key-router/master/scripts/install.sh | sh
```

</details>

<details>
<summary><b>Docker</b> · linux/amd64</summary>

```sh
docker run -d --name amkr -p 127.0.0.1:8000:8000 -v amkr-data:/data ghcr.io/sparrived/auto-model-key-router:latest
docker exec amkr amkr --show-api-key
```

The container is already running. Sign in below. The `/data` volume preserves configuration, metrics and logs. The port is bound to host loopback only.

</details>

<details>
<summary><b>Build from source</b> · Go 1.24.2+</summary>

Run `go build ./cmd/amkr` at the repository root, then `./amkr` (`.\amkr.exe` on Windows). The [embedded UI](webui/) is checked in. After editing the [frontend](web/), run `npm ci` and `npm run build` in `web/` before rebuilding the binary.

</details>

## First request

### 1 · Start and sign in

```sh
amkr --serve-foreground
```

Leave the process running. In a second terminal run `amkr --show-api-key` and sign in to the [console](http://127.0.0.1:8000/ui/) with the printed local admin key. The first run creates a configuration with a random key and empty provider and model lists.

> [!WARNING]
> The admin key can change configuration. Keep both admin and upstream keys out of clients. Create a separate access key for each application.

### 2 · Create a route called `daily`

1. **Providers (供应商)** → add a provider, its base URL and a key. Check the probe results and note a chat model the key can use.
2. **Model routing (模型路由)** → **Add model (添加模型)**. Name it `daily`, choose priority and bind the provider and key. Set **upstream model** to the real ID, e.g. `gpt-4o-mini`. Leaving it blank sends `daily` upstream unchanged.
3. **Access keys (访问密钥)** → create and enable a key, allowing only `daily`. Copy it for the next step.

### 3 · Check visibility, then send a message

Run in Bash. The first response should include `daily` in `data`. The second request calls your upstream and may incur charges.

```bash
read -rsp "AMKR access key: " AMKR_KEY; echo
BASE=http://127.0.0.1:8000/v1

curl -sS "$BASE/models" -H "Authorization: Bearer $AMKR_KEY"

curl -sS "$BASE/chat/completions" \
  -H "Authorization: Bearer $AMKR_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"daily","messages":[{"role":"user","content":"Reply with OK"}]}'
```

> [!TIP]
> Try the target in **模型路由 → daily → 试验场试跑**. If it works there but not in the client, check the providers and models allowed by the access key. Aliases need separate permission.

## Routing

Each target combines a **provider, key and upstream model ID**. When you add a second target to `daily`, choose how AMKR should use it:

| Goal | Mode | Target selection |
| :--- | :--- | :--- |
| Keep a backup | `priority` | Try eligible targets in the configured order. |
| Share traffic | `round_robin` | Rotate the starting point across eligible targets. |
| Pin the first target | `only_first` | Keep the other entries configured but out of this selection. |

For example, if `north / main` returns `429`, priority routing can try `north / backup` when retries are allowed and budget remains. Repeated failures can put a key on cooldown. Not every error triggers a retry: a timeout after media submission may hide a successful job, so replaying it could double the charge.

### Beyond key rotation

- **Route by endpoint.** Enable `unified-model` to send chat and embeddings to different models under one name, or override just the embeddings endpoint for `daily`.
- **Pin task settings.** Define a model, fallback and parameters for a task such as summarization. Pass the task ID (e.g. `TASK_000001`) as `model`.
- **Connect coding tools.** Preview settings for Claude Code, Codex or Pi Agent under Integrations. Entry points include `/v1/messages`, `/v1/responses` and `/v1/chat/completions`. Availability depends on the target.
- **Track projects separately.** Assign workspace inference keys and share a dedicated usage panel. Use the status, usage and cost pages to investigate changes.
- **Protect credentials in prompts.** Preview how AMKR masks keys and passwords in messages and tool history, or block matching requests. [Credential redaction](docs/USAGE.md#凭据脱敏) is off by default.

<details>
<summary><b>Configuration and operations</b></summary>

Use `amkr --show-config` for a configuration summary and `amkr --show-address` for the address. For background operation use `amkr --serve`, `amkr --status` and `amkr --stop`. If you pass `--config`, use the same path for inspection commands.

The default file is `router-config.json`. Protect backups because they contain secrets. The [example configuration](router-config.example.json) illustrates the fields; do not reuse placeholder credentials.

- Windows · `%LOCALAPPDATA%\AutoModelKeyRouter`
- macOS · `~/Library/Caches/AutoModelKeyRouter`
- Linux · `${XDG_CACHE_HOME:-$HOME/.cache}/auto-model-key-router`
- Docker · `/data/auto-model-key-router`

</details>

## Docs

[Usage](docs/USAGE.md) · [CLI](docs/CLI.md) · [HTTP API](docs/API.md) · [Media adapters](docs/MEDIA_ADAPTER.md) · [Workspaces](docs/WORKSPACE.md) · [Embedded panel](docs/PANEL.md) · [Updates](docs/UPDATES.md)

---

[MIT](LICENSE) © Sparrived　·　[Changelog](CHANGELOG.md)　·　[Issues](https://github.com/Sparrived/auto-model-key-router/issues)
