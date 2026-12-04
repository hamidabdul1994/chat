# GoChat

Real-time group chat with file sharing, built in Go. Supports peer-to-peer server federation — multiple GoChat servers can join each other so users on `chat1.domain.com` and `chat2.domain.com` share one unified conversation and can exchange files in both directions.

---

## Features

| | Local client (`localhost`) | Remote client (LAN IP) |
|---|---|---|
| Text chat | ✅ | ✅ |
| Upload file from browser | ✅ | ✅ |
| Share file by server path | ✅ | ❌ hidden |
| Download shared files | ✅ | ✅ |
| Session / username persistence | ✅ | ✅ |
| Chat history on reconnect | ✅ | ✅ |
| Drag-and-drop file sharing | ✅ | ✅ |
| **Federated with other servers** | ✅ | ✅ |

---

## Prerequisites

| Method | Requirement |
|---|---|
| Docker Compose (recommended) | Docker Desktop ≥ 4.x |
| Single Docker container | Docker Desktop ≥ 4.x |
| Native | Go ≥ 1.21 |
| `make` (optional) | Pre-installed on Linux/Mac. Windows: `winget install GnuWin32.Make` or `choco install make` |

---

## Quick Start

### Option A — Single server (Docker)

```bash
make deploy          # build image + start on :8080

# or without make:
docker build -t gochat .
docker run -d --name gochat -p 8080:8080 -v C:/:/c \
  -e GOCHAT_PEER_SECRET=changeme gochat
```

Open `http://localhost:8080`

---

### Option B — Federated demo (two servers + bridge, one command)

```bash
PEER_SECRET=mysecret make compose-up

# or without make:
PEER_SECRET=mysecret docker compose up -d
```

| URL | Server |
|---|---|
| `http://localhost:8080` | chat1 |
| `http://localhost:8082` | chat2 |

Users on both servers see each other's messages and can download each other's files.

---

### Option C — Native Go

```bash
make run
# or
.\run.ps1            # Windows PowerShell
```

---

## Peer Federation (Bridge)

The **bridge** (`bridge/main.go`) is a standalone process that joins two or more independent GoChat servers into a single federated network. Users on any server can send messages and share files with users on every other server, without changing anything in the browser.

---

### Architecture

```
                        ┌─────────────────────────────────────┐
  chat1.example.com     │            GoChat Bridge             │     chat2.example.com
  ─────────────────     │  ─────────────────────────────────── │     ─────────────────
  Alice, Bob      ◄────►│  ServerConn          ServerConn      │◄───► Carol, Dave
  (port 8080)     WS    │  [chat1:8080]        [chat2:8080]    │ WS   (port 8080)
                        │       │                   │          │
                        │       └──── fan-out ───────┘         │
                        └─────────────────────────────────────┘
                               (also chat3, chat4 …)
```

**Message flow (text):**

```
Alice (chat1) sends "hello"
  → chat1 broadcasts to all chat1 clients (including bridge)
  → bridge receives it, stamps peerOrigin = "chat1"
  → bridge forwards to chat2
  → chat2 broadcasts to Carol & Dave
  → Carol sees:  Alice  [via chat1]  "hello"
```

**Message flow (file):**

```
Bob (chat1) shares report.pdf
  → chat1 stores file with token T1
  → bridge receives file message (token T1)
  → bridge downloads report.pdf from chat1/download?token=T1
  → bridge uploads to chat2/upload → gets new token T2
  → bridge forwards file message with token T2 to chat2
  → Dave clicks Download → fetches from chat2/download?token=T2
    (no dependency on chat1 at download time)
```

**Loop prevention:**  
Every message carries a unique `msgId`. The bridge records each `msgId` it forwards. When a forwarded message echoes back (chat2 → bridge), the bridge recognises the `msgId` and discards it — preventing infinite relay loops even with three or more servers.

---

### Prerequisites

Before running the bridge you need:

- The GoChat **server** binary or Docker image built from this repo.
- Both (all) servers reachable from the machine that runs the bridge — either on a LAN, via domain names, or through a VPN.
- A shared **peer secret** string chosen by you (any non-empty value). It must be identical on every server and in the bridge config.
- The bridge machine must be able to reach both the **WebSocket endpoint** (`/ws`) and the **HTTP endpoints** (`/upload`, `/download`) on every server.

---

### Step-by-step setup

#### Step 1 — Configure each server with a peer secret

The server only accepts bridge connections when `GOCHAT_PEER_SECRET` is set. Use the same value on every server.

**Docker (single container):**

```bash
docker run -d --name gochat -p 8080:8080 \
  -e GOCHAT_PEER_SECRET=mysecret \
  -v C:/:/c \
  gochat
```

**Docker Compose (sets it automatically via `PEER_SECRET`):**

```bash
# Linux / Mac / WSL
PEER_SECRET=mysecret docker compose up -d

# Windows PowerShell
$env:PEER_SECRET="mysecret"; docker compose up -d
```

**Native Go:**

```bash
# Linux / Mac
GOCHAT_PEER_SECRET=mysecret go run main.go

# Windows PowerShell
$env:GOCHAT_PEER_SECRET="mysecret"; go run main.go
```

> Servers started **without** `GOCHAT_PEER_SECRET` silently reject any bridge connection attempt.

---

#### Step 2 — Build the bridge

**Native binary (requires Go ≥ 1.21):**

```bash
make bridge-build
# produces: ./bridge/gochat-bridge  (./bridge/gochat-bridge.exe on Windows)
```

**Docker image:**

```bash
make bridge-docker-build
# or
docker build -t gochat-bridge -f bridge/Dockerfile .
```

---

#### Step 3 — Start the bridge

The bridge needs two environment variables (or flags):

| Variable / flag | Description |
|---|---|
| `GOCHAT_PEER_SECRET` / `-secret` | Must match the secret set on every server |
| `GOCHAT_PEERS` / `-peers` | Comma-separated WebSocket URLs of all servers to bridge |

**Native — Linux / Mac:**

```bash
GOCHAT_PEER_SECRET=mysecret \
GOCHAT_PEERS=ws://chat1.example.com:8080/ws,ws://chat2.example.com:8080/ws \
./bridge/gochat-bridge
```

**Native — Windows PowerShell:**

```powershell
$env:GOCHAT_PEER_SECRET = "mysecret"
$env:GOCHAT_PEERS       = "ws://chat1.example.com:8080/ws,ws://chat2.example.com:8080/ws"
.\bridge\gochat-bridge.exe
```

**Using flags instead of env vars:**

```bash
./bridge/gochat-bridge \
  -secret mysecret \
  -peers  ws://chat1.example.com:8080/ws,ws://chat2.example.com:8080/ws
```

**Docker container:**

```bash
docker run -d --name gochat-bridge \
  -e GOCHAT_PEER_SECRET=mysecret \
  -e GOCHAT_PEERS=ws://chat1.example.com:8080/ws,ws://chat2.example.com:8080/ws \
  gochat-bridge
```

**Docker Compose (all-in-one — chat1 + chat2 + bridge):**

```bash
# Linux / Mac / WSL
PEER_SECRET=mysecret docker compose up -d

# Windows PowerShell
$env:PEER_SECRET="mysecret"; docker compose up -d
```

Compose uses the service names (`chat1`, `chat2`) as hostnames, so no IP addresses are needed.

---

#### Step 4 — Verify it's working

**Check bridge logs:**

```bash
# Docker
docker logs -f gochat-bridge

# Compose
docker compose logs -f bridge
```

Expected output on successful connection:

```
GoChat Bridge — federating 2 servers:
  • chat1.example.com:8080  (ws://chat1.example.com:8080/ws)
  • chat2.example.com:8080  (ws://chat2.example.com:8080/ws)
[chat1.example.com:8080] connecting…
[chat1.example.com:8080] connected
[chat2.example.com:8080] connecting…
[chat2.example.com:8080] connected
```

**Test federation:**

1. Open `http://chat1.example.com:8080` in one browser tab — join as **Alice**.
2. Open `http://chat2.example.com:8080` in another tab — join as **Carol**.
3. Alice sends "hello" → Carol sees **Alice `via chat1`** "hello".
4. Carol sends a file → Alice sees the download card and can download it from chat1's own server.

---

### What users see

Messages forwarded from another server display an amber **`via <server>`** badge next to the sender's name so users always know the origin:

```
┌─────────────────────────────────────────┐
│  Alice  [via chat1.example.com:8080]    │
│  Hey everyone!                          │
│                                    14:32│
└─────────────────────────────────────────┘
```

---

### Federating three or more servers

Pass all server URLs as a comma-separated list. The bridge fans every message out to all other servers:

```bash
./bridge/gochat-bridge \
  -secret mysecret \
  -peers  ws://chat1:8080/ws,ws://chat2:8080/ws,ws://chat3:8080/ws
```

To add a third server to the Compose setup, append it to `docker-compose.yml`:

```yaml
  chat3:
    build: .
    ports:
      - "8082:8080"
    environment:
      GOCHAT_PEER_SECRET: "${PEER_SECRET:-changeme}"

  bridge:
    environment:
      GOCHAT_PEERS: "ws://chat1:8080/ws,ws://chat2:8080/ws,ws://chat3:8080/ws"
```

---

### Reconnection behaviour

The bridge automatically retries any disconnected server every **5 seconds**. You do not need to restart the bridge when a server reboots. All other server connections remain active during the retry.

---

### Security notes

- The peer secret is transmitted in the WebSocket query string (`?peer_secret=…`). Use **TLS (`wss://`)** in production so it is not sent in plaintext.
- A server with no `GOCHAT_PEER_SECRET` set ignores the query param entirely — federation is opt-in.
- A peer client (bridge) can set arbitrary usernames for forwarded messages. Regular browser clients are always assigned their own WebSocket handshake username and cannot impersonate others.
- The bridge has no web UI and exposes no HTTP port. It only initiates outbound WebSocket connections.

---

### Troubleshooting

| Symptom | Likely cause | Fix |
|---|---|---|
| `connect failed: connection refused` | Server not running or wrong port | Verify server is up: `curl http://chat1:8080` |
| `connect failed: websocket: bad handshake` | Wrong or missing peer secret | Check `GOCHAT_PEER_SECRET` matches on server and bridge |
| Messages appear on same server but not the other | Bridge not connected to both servers | Check `docker logs gochat-bridge` for errors |
| Files download fine locally but fail from federated server | Bridge couldn't reach `/upload` on destination | Ensure bridge can HTTP-reach both servers, not just WS |
| Duplicate messages | Two bridge instances running | Run only one bridge instance per server group |
| `at least 2 peer servers are required` | Only one URL in `GOCHAT_PEERS` | Provide at least two comma-separated URLs |

---

## Makefile Reference

```
make help
```

### Single-server

| Target | Description |
|---|---|
| `make deploy` | Build Docker image + start container **(first run)** |
| `make docker-build` | Build the Docker image |
| `make docker-run` | Start container (builds if needed) |
| `make docker-stop` | Stop and remove container |
| `make docker-restart` | Rebuild and restart |
| `make docker-logs` | Stream live logs |
| `make docker-clean` | Remove container + image |
| `make run` | Native `go run main.go` |
| `make build` | Compile `./chat` binary |
| `make clean` | Remove binaries + stop container |

### Bridge

| Target | Description |
|---|---|
| `make bridge-build` | Compile `./bridge/gochat-bridge` binary |
| `make bridge-run` | Build + run bridge (reads `GOCHAT_PEERS`, `GOCHAT_PEER_SECRET`) |
| `make bridge-docker-build` | Build bridge Docker image |

### Federation (Compose)

| Target | Description |
|---|---|
| `make compose-up` | Start chat1 + chat2 + bridge |
| `make compose-down` | Stop all compose services |
| `make compose-logs` | Tail all compose logs |
| `make compose-build` | Rebuild all compose images |

### Variable overrides

```bash
make docker-run PORT=9090
make docker-run VOLUMES="-v C:/:/c -v D:/:/d"
make compose-up PEER_SECRET=strongpassword
```

---

## Accessing from Other Machines

Find your LAN IP:

```powershell
# Windows
ipconfig | Select-String "IPv4"
```

Share with others on the same network:

```
http://192.168.1.XX:8080
```

> **Firewall** — allow inbound TCP on the port if others can't connect:
> ```powershell
> New-NetFirewallRule -DisplayName "GoChat" -Direction Inbound -Protocol TCP -LocalPort 8080 -Action Allow
> ```

---

## File Sharing

### Remote clients — browser upload
Click **📎 Attach** or drag a file onto the chat. The file uploads to the server and a download card broadcasts to all users (including federated servers).

Browser uploads are **chunked** (8 MB chunks, 3 in parallel, each retried up to 6 times with backoff). The download card is only posted after every chunk is confirmed and the server has assembled the file, so a flaky connection never produces a broken file.

| Endpoint | Purpose |
|---|---|
| `POST /upload/init` `{fileName, fileSize}` | Start an upload → `{uploadId, chunkSize, totalChunks}` |
| `PUT /upload/chunk?uploadId=&index=N` | Raw bytes of chunk N (any order, safe to resend) |
| `GET /upload/status?uploadId=` | Which chunks the server already has |
| `POST /upload/complete?uploadId=` | Assemble → `{token, fileName, fileSize}`; `409` with `missing` list if incomplete |
| `POST /upload` | Single-request multipart upload (used by the bridge) |

Unfinished uploads are deleted after 1 hour of inactivity.

### Local clients — server path (`localhost` only)
The **🖥️ Server path** input appears at the bottom. Type a full path and press `Share Path` or `Enter`:

```
C:\Users\you\Documents\report.pdf
```

> Server-path sharing is blocked for remote clients at both the UI and server level.

---

## Project Structure

```
.
├── main.go                # Chat server
├── bridge/
│   ├── main.go            # Peer bridge binary
│   └── Dockerfile         # Bridge container image
├── static/
│   └── index.html         # Single-page UI
├── Dockerfile             # Chat server image (multi-stage)
├── docker-compose.yml     # chat1 + chat2 + bridge federation demo
├── Makefile
├── run.ps1                # PowerShell quick-start
├── go.mod
└── go.sum
```

---

## Configuration Reference

| Variable | Default | Where | Description |
|---|---|---|---|
| `GOCHAT_PEER_SECRET` | _(unset)_ | server + bridge | Shared secret for federation; leave unset to disable |
| `GOCHAT_PEERS` | _(unset)_ | bridge | Comma-separated WS URLs |
| `GOCHAT_MAX_UPLOAD_MB` | `2048` | server | Max upload size in MB |
| `PORT` (make) | `8080` | Makefile | Host port mapped to container |
| `VOLUMES` (make) | `-v C:/:/c` | Makefile | Docker volume mounts |
| `PEER_SECRET` (make) | `changeme` | Makefile / compose | Secret passed to containers |

---

## Limits

| Setting | Value |
|---|---|
| Max upload size | 2 GB (set `GOCHAT_MAX_UPLOAD_MB` to change) |
| Upload chunk size | 8 MB |
| Chat history (in memory) | Last 100 messages |
| WebSocket read limit | 512 KB per message |
| Ping / keepalive | Every 54 s |
| Message dedup window (bridge) | 5 minutes |
