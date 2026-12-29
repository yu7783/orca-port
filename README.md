# Orca Port

[日本語](README_JA.md)

**Your chat answers quickly, even while a big batch is running.** Orca Port is a queue that sits in front of the local LLM on your PC. Every app sends its requests to one place, and the reply someone is waiting for goes first. There are no priorities to set up.

![Queue screen](docs/images/queue-desktop-en.png)

<sub>Shown with sample data. [Phone view](docs/images/queue-phone-en.png)</sub>

- **Drop-in** — OpenAI- and Ollama-style APIs. For most apps, you only change the address to `http://127.0.0.1:18100`
- **Bundles, not requests** — 120 summaries show up as one row that you can postpone, hold or cancel together
- **Knows when to stop** — pauses while a game you listed is running, when the GPU is hot, and for background work outside the hours you set
- **Control it from your phone** — reorder, pause and check the PC over Tailscale
- **Cloud only with permission** — allowed per app, protected by an app key and a monthly limit. It never moves a request to the cloud just because the PC is busy or something failed
- **Your text stays out of the logs** — logs and history hold times, app names, model names and counts. Jobs kept for resuming are encrypted on disk

It is a small Go program with no third-party libraries. Inference is done by `llama-server` from [llama.cpp](https://github.com/ggml-org/llama.cpp).

> 0.1 is the first version. Settings and APIs may still change.

## How much difference does it make?

Waiting time for a short chat message sent while 24 summaries are running (GTX 1660 SUPER 6GB, a 4B-class Gemma model, 3 runs each, 15 chat messages).

| What runs next | First character (median) | First character (longest) | Full reply (median) | All 24 summaries done |
|---|---|---|---|---|
| First come, first served | 50.1 s | 70.7 s | 51.9 s | 78 s |
| Priority only | 2.7 s | 5.6 s | 6.0 s | 84 s |
| **Orca Port** | **1.1 s** | **1.9 s** | **2.7 s** | 89 s |

The batch pays for this. It took 15% longer here, and 19% longer when two apps ran batches at the same time. If chat and batch work never overlap, there is no difference. These are results from one PC. See [conditions and full data](docs/計測結果.md) (Japanese).

## Getting started (Windows 10 / 11, x64)

1. Get the installer or zip from [Releases](https://github.com/yu7783/orca-port/releases)
2. Open the screen from the Orca Port icon in the notification area (`http://127.0.0.1:18100/ui/`)
3. Follow the screen to install `llama-server` and register a GGUF model you already have
4. Change the address in your apps

| App type | Address |
|---|---|
| OpenAI-compatible | `http://127.0.0.1:18100/v1` (any API key works) |
| Ollama | `http://127.0.0.1:18100` |

The `ollama` command also works with `OLLAMA_HOST=127.0.0.1:18100` for `list`, `ps`, `show`, `run` and `stop`. It cannot `pull` models.

The program is not code-signed, so SmartScreen will warn you. Check the file against `SHA256SUMS` before you run it.

### From the command line

```powershell
orcaport init -server C:\llama\llama-server.exe -model C:\models\model.gguf
orcaport serve
orcaport queue
```

## How it picks what runs next

1. Requests of the same kind that keep arriving are grouped into a bundle
2. A streaming request means someone is waiting, so it goes ahead of batch work
3. While a reply is being written, no other long prompt is started, because `llama-server` nearly stops generating while it reads one
4. Work that has waited too long moves up, so nothing is postponed forever

The design notes and measurements are in Japanese: [queue design](docs/キュー設計.md), [hardware measurements](docs/実機特性.md).

## Using it from your own app

Add headers to name a bundle or set a priority.

```http
POST /v1/chat/completions
X-Orca-App: my-app
X-Orca-Bundle: chapter3-summary
X-Orca-Priority: background
```

You can also submit a job, get a ticket and collect the result later. Those jobs continue after a restart. See the [job API](docs/専用API.md) (Japanese).

## Security

- Port 18100 is **for this PC only** and can be managed without a key. Do not forward or publish it. Other users of the same PC can reach it too
- Port 18101, for phones, is off by default. When it is on, only registered devices can use it
- Cloud API keys are encrypted with Windows DPAPI

## What has been tested

| | Status |
|---|---|
| Windows 11 + NVIDIA GTX 1660 SUPER 6GB + a Gemma model | Tested on real hardware |
| OpenAI and Ollama formats (chat, streaming, tool calls, JSON output) | Tested on real hardware |
| Cloud providers, batch discounts, phones (Tailscale, notifications) | Automated tests against mock servers only. Not tried with the real services |
| Downloads | The zip version starts and runs. The installer has not been run yet |
| Compressing long chats (RPAC, off by default) | Experimental. [Results](docs/計測結果.md) (Japanese) |
| AMD / Intel GPUs | Not tested |
| macOS / Linux | No downloads. Only the core is covered by automated tests. Cloud, phone access and game detection do not work, and it has not been tried in real use |

## Building

You need Go 1.27 or later.

```powershell
go test ./...
pwsh scripts/build.ps1 -Version 0.1.0
```

## License

[MIT](LICENSE)
