# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Overview

**IAM_PEDRO** is a multi-platform AI chatbot for Twitch and Discord that integrates with LLMs via llama.cpp, includes web search capabilities, database persistence, and metrics monitoring. Pedro serves as an AI assistant for SoyPeteTech's streaming community.

## Build and Development Commands

### Building
```bash
# Build all packages
go build ./...

# Build specific platforms
go build -o bin/discord ./cli/discord
go build -o bin/twitch ./cli/twitch
go build -o bin/keepalive ./cli/keepalive

# Run Discord bot locally
go run ./cli/discord -model "your-model-name" -errorLevel debug

# Run Twitch bot locally. kei-proxy must be running, with KEI_RUNTIME_SOCKET_PATH and
# KEI_RUNTIME_TOKEN exported; the bot exits at startup without an active Kei model profile
go run ./cli/twitch -errorLevel debug

# In a container: the image runs kei-proxy itself. Needs KEI_RUNTIME_TOKEN and
# KEI_RUNTIME_CONTROL_PLANE_URL instead of a socket
./test-local.sh twitch

# Run with stream context (provides Pedro with info about what's happening)
go run ./cli/twitch -streamConfig "configs/streams/golang-nov-2025.yaml"
```

### Testing
```bash
# Run all tests with coverage
go test ./... -v -cover -covermode=atomic

# Run specific package tests
go test ./ai/twitchchat/ -v
go test ./duckduckgo/ -v
```

### Linting
```bash
# Run golangci-lint (installed as tool)
go tool -modfile=golangci-lint.mod golangci-lint run

# Update golangci-lint
go get -tool -modfile=golangci-lint.mod github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest
```

### Database Operations
```bash
# Run migrations (using goose)
goose -dir database/migrations postgres $POSTGRES_URL up

# Create new migration
goose -dir database/migrations create migration_name sql
```

### Docker
```bash
# Build containers
docker build -f cli/discord/discordBot.Dockerfile -t pedro-discord .
docker build -f cli/twitch/twitchBot.Dockerfile -t pedro-twitch .
docker build -f cli/keepalive/keepaliveBot.Dockerfile -t pedro-keepalive .

# Run with required environment variables. KEI_RUNTIME_TOKEN is exported, not
# written here; the volume keeps kei-proxy's state
docker run -v pedro-twitch-data:/data \
  -e KEI_RUNTIME_TOKEN -e KEI_RUNTIME_CONTROL_PLANE_URL="https://app.haikeilabs.com" \
  -e POSTGRES_URL="" -e TWITCH_ID="" -e TWITCH_SECRET="" \
  -e POSTGRES_VECTOR_URL="" pedro-twitch

# Run with stream config (mount configs directory)
docker run \
  -v $(pwd)/configs:/app/configs:ro \
  -v pedro-twitch-data:/data \
  -e KEI_RUNTIME_TOKEN -e KEI_RUNTIME_CONTROL_PLANE_URL="https://app.haikeilabs.com" \
  -e POSTGRES_URL="" -e TWITCH_ID="" -e TWITCH_SECRET="" \
  pedro-twitch \
  -streamConfig "/app/configs/streams/golang-nov-2025.yaml"

# Run keepalive service (uses prod.env with 1Password)
docker run pedro-keepalive
# Environment variables are loaded from prod.env via 1Password CLI
```

### Deployment
The Twitch image runs kei-proxy and the bot in one container (`deploy/kei/entrypoint.sh`); the container
exits if either stops. The Deployment must:
- set `KEI_RUNTIME_TOKEN` (from a secret) or `KEI_RUNTIME_TOKEN_FILE`, and `KEI_RUNTIME_CONTROL_PLANE_URL`
- run as UID/GID 10001 with `fsGroup: 10001`
- mount volumes on `/data` and `/run/kei-proxy`. Not on `/data/kei-proxy`: kei-proxy must own that directory
- pass bot flags with `args:`. `command:` replaces the entrypoint and skips kei-proxy
- keep `terminationGracePeriodSeconds` at 30 or more: stopping can take 20 seconds

**Deploy this image only together with** pedro-ops#40 (the OpenBao role for the token) and the
`charts/pedro-bots` change that turns Kei on. The chart without it runs `/app/twitch/twitch`, which this
image does not have.

kei-proxy has 60 seconds in total to bootstrap and become ready; `KEI_PROXY_READY_TIMEOUT` (whole seconds)
changes that. Exit codes are listed in `deploy/kei/entrypoint.sh`. To ship a new kei-proxy, change
`kei-proxy.version` and `kei-proxy.sha256` in `deploy/kei` in one PR.

Both bots run as pods in a k3s (Kubernetes) cluster. Images are pushed to the ZOT registry
at `100.81.89.62:5000`. K8s manifests live in the `pedro-ops` repo.

```bash
# Build image and push to ZOT registry
podman build -f cli/twitch/twitchBot.Dockerfile -t 100.81.89.62:5000/pedro-twitch:<TAG> .
podman push 100.81.89.62:5000/pedro-twitch:<TAG>

# Apply k8s manifests (from pedro-ops repo)
kubectl apply -f scripts/k8s/chatbot/

# Check pod status
kubectl get pods -n chatbot

# View logs
kubectl logs -n chatbot -l app=pedro-twitch -f
kubectl logs -n chatbot -l app=pedro-discord -f
```

## Architecture

### Core Components

**Two Separate Entry Points**
The project has two independent CLI applications in `cli/`:
- **Discord bot** (`cli/discord/discord.go`): Handles Discord slash commands and interactions
- **Twitch bot** (`cli/twitch/twitch.go`): Connects to Twitch IRC and responds to chat messages

Each bot runs as a separate pod in the k3s cluster in production.

**AI Layer (`/ai/`)**
- `chatter.go` - Core interface defining `Chatter` contract for all bot implementations
- `agent/` - Shared tool calling logic (web search tool, tool definitions, parsers)
- `twitchchat/` - Twitch-specific LLM client with async web search integration via tool calling
  - Maintains rolling chat history (max 10 messages)
  - Uses system prompt from `ai.PedroPrompt`
  - Implements `SingleMessageResponse()` for one-off chat replies
- `discordchat/` - Discord-specific LLM client with 20 questions game support and tool calling
  - Supports `/askPedro` for single questions
  - Supports `/stumpPedro` for interactive 20 questions game
  - Different interface than Twitch due to Discord's threading model
- Pedro's personality is defined in `ai.PedroPrompt` constant

**Platform Integration**
- `/discord/` - Discord bot with slash commands (`/askPedro`, `/stumpPedro`, `/helpPedro`)
  - `setup.go`: Discord session setup and command registration
  - `commands.go`: Command definitions (`AddCommands()`)
  - `ask.go`: `/askPedro` handler
  - `stump_pedro.go`: `/stumpPedro` handler for 20 questions
- `/twitch/` - Twitch IRC client with OAuth authentication and message handling
  - `connection.go`: IRC setup and lifecycle (`SetupTwitchIRC`, `ConnectIRC`)
  - `handleMessage.go`: Message parsing and routing to LLM
  - `auth.go`: OAuth token management for Twitch API
  - Hardcoded channel: `peteTwitchChannel = "soypetetech"`
- `/types/` - Shared data structures including `TwitchMessage` and `WebSearchRequest`

**External Services**
- `/duckduckgo/` - Web search client for real-time information retrieval
- LLM integration via langchain-go connecting to llama.cpp (not OpenAI)

**Infrastructure**
- `/database/` - PostgreSQL with embedded migrations, supports vector embeddings
  - Uses `sqlx` and `lib/pq` for Postgres connectivity
  - Uses `goose` for embedded migrations (in `database/migrations/`)
  - **Important**: Database migrations run automatically on startup in `NewPostgres()`
  - **Warning**: `database/connect-postgres.go` contains a `TODO: do not commit` with a `goose.DownTo()` call that should be removed before production merges
  - Two writer interfaces:
    - `ChatResponseWriter`: For Twitch message storage
    - `DiscordWriter`: For Discord message storage
- `/logging/` - Structured JSON logging with slog
  - Supports log levels: debug, info, warn, error
  - Configured via `-errorLevel` CLI flag
- `/metrics/` - Prometheus metrics + expvar + pprof
  - Discord bot exposes metrics on port 6060
  - Twitch bot exposes metrics on port 6061
  - Prometheus server runs on separate host (100.125.196.1:9090)
  - Includes `/healthz` endpoint for health checks
- `/keepalive/` - Health monitoring service that checks bot health and sends Discord alerts

### Data Flow

1. **Message Reception**: Discord slash commands or Twitch chat messages
2. **AI Processing**: Messages go through platform-specific LLM clients
3. **Web Search Integration**: LLM uses tool calling to trigger web searches when needed
4. **Response Handling**: Immediate response + async follow-up with search results
5. **Persistence**: All interactions stored in PostgreSQL with chat history management

### Key Environment Variables

```bash
# Required for both bots
LLAMA_CPP_PATH="http://127.0.0.1:8080"  # llama.cpp server endpoint (Twitch: moderation and FAQ only)
MODEL=""                                 # default for the Twitch bot's -model flag (moderation and FAQ only)
POSTGRES_URL=postgres://...              # Main database connection
POSTGRES_VECTOR_URL=""                   # Vector database for embeddings

# Discord bot
DISCORD_SECRET=...                       # Discord bot token

# Twitch bot
TWITCH_ID=...                           # Twitch OAuth client ID
TWITCH_SECRET=...                       # Twitch OAuth client secret
KEI_RUNTIME_CONTROL_PLANE_URL=...       # Kei gateway URL, for kei-proxy; required in the image
KEI_RUNTIME_SOCKET_PATH=...             # kei-proxy socket; required, set by the image
KEI_RUNTIME_TOKEN=...                   # Kei runtime token, for kei-proxy and the bot's calls to it
KEI_SERVICE_PRINCIPAL_NAME=...          # Pedro's Kei identity (requires the socket)
```

## Important Implementation Details

### Web Search Flow
- Pedro uses OpenAI function calling to trigger web searches via the `web_search` tool
- Tool definition and parsing logic is shared in `ai/agent` package
- When LLM calls the tool, immediate response: "one second and I will look that up for you"
- Async function performs DuckDuckGo search via `WebSearchTool` and generates informed follow-up response
- Chat history is preserved and passed to the async search function
- Metrics tracked: `WebSearchSuccessCount` and `WebSearchFailCount` (both platforms)

### Database Schema
Key tables: `twitch_chat`, `bot_response`, `discord_ask_pedro`, `discord_twenty_questions_games`

### Model selection (Twitch chat)
- Chat takes its model and endpoint only from the agent's Kei model profile, read through the kei-proxy socket (`internal/pedro/model.go`). There is no other source
- Startup: the bot exits with the reason when there is no socket, the profile is unassigned or not active, or it cannot be read after 3 attempts
- The profile is re-read every 5 minutes (`-modelRefreshInterval`), and at most once per 30 seconds after a turn that failed because the backend is unavailable or chat is paused. A change applies from the next turn
- A failed or incomplete re-read changes nothing. When the profile is unassigned or not active, chat is paused: Pedro calls no model and sends no reply until a profile is active again
- Metrics: `model_profile_refresh_count`, `model_profile_refresh_fail_count`, `model_swap_count`, `chat_paused_no_active_profile` (1 while paused)
- `MODEL` (or `-model`) and `LLAMA_CPP_PATH` are only for the FAQ service and the moderation monitor, which do not use the profile. The bot exits at startup if either is missing while one of them is on

### LLM Integration
- Uses langchain-go, not direct OpenAI API
- Connects to local llama.cpp server (development) or containerized deployment
- OpenAI-compatible API pattern via langchain-go:
  1. Set fake `OPENAI_API_KEY` environment variable (required by library)
  2. Use `LLAMA_CPP_PATH` environment variable for the actual LLM endpoint (Twitch: moderation and FAQ only)
  3. The setup functions automatically append `/v1` to the path if needed
  4. Pass model name via `-model` CLI flag (must match model loaded in llama.cpp; Twitch: moderation and FAQ only)
- Context window management: chat history limited to 10 messages
- Temperature: 0.7, Max length: 500 characters

### Platform-Specific Features
- **Twitch**: Real-time chat integration, responds to mentions of "pedro", "Pedro", "llm", "LLM", "bot"
  - Specific trigger patterns match (implemented in `twitch/handleMessage.go`)
- **Discord**: Thread-based conversations, 20 questions game, slash command interface

### Pedro's Personality
- Assistant for SoyPeteTech (Miriah Peterson), a software streamer in Utah
- Focuses on Golang and Data/AI content
- Uses custom emotes: soypet2Thinking, soypet2Dance, soypet2ConfusedPedro, etc.
- Explicitly avoids Java and JavaScript discussions
- Response limit: 500 characters, no newlines

### Stream Context Configuration
- **Purpose**: Provide Pedro with information about what's happening on stream
- **Location**: `configs/streams/*.yaml` files
- **Usage**: `-streamConfig` CLI flag with path to config file
- **Types**: Supports meetups, live coding sessions, conferences, workshops
- **Benefits**: Pedro can answer questions about events, speakers, topics, schedules

**Config Structure**:
- `metadata`: Name, date, duration
- `event_info`: Title and description
- `speakers`: Speaker bios and talk information
- `schedule`: Timeline of events
- `forge_info`: For Forge Utah meetup events
- `bot_instructions`: Key points and response style

**Files**:
- `ai/meetup_config.go`: Config loader and prompt generator
- `ai/twitchchat/setup.go`: `SetupWithStreamConfig()` function
- `ai/twitchchat/llm.go`: Injects stream context into system prompt (line 33-38)

**Examples**:
- `configs/streams/golang-nov-2025.yaml`: Meetup event
- `configs/streams/live-coding-template.yaml`: Regular coding stream
- See `configs/streams/README.md` for Docker mounting and detailed usage

**Docker**: Mount configs directory as volume:
```bash
docker run -v $(pwd)/configs:/app/configs:ro pedro-twitch \
  -streamConfig "/app/configs/streams/your-config.yaml"
```

### LLM Response Cleanup
- All LLM responses are cleaned via `ai.CleanResponse()` which:
  - Removes newlines (Twitch has strict message format requirements)
  - Strips instruction markers (`<|im_start|>`, `<|im_end|>`)
  - Removes leading `!` and `/` to prevent command injection

### Metrics and Monitoring
- Prometheus metrics exposed on ports 6060/6061
- Use `metrics.<MetricName>.Add(1)` to increment counters
- Key metrics: `TwitchConnectionCount`, `TwitchMessageRecievedCount`, `SuccessfulLLMGenCount`, `FailedLLMGenCount`, `EmptyLLMResponseCount`
- Tracks message counts, LLM generation success/failure, response times
- Structured logging with trace IDs for request correlation
- `/healthz` endpoint available on all bots for health checks
- KeepAlive service monitors bot health with exponential backoff and Discord alerting

## Testing
- Unit tests for core logic in `ai/helpers_test.go` and `ai/twitchchat/llm_test.go`
- Integration tests for message handling in `twitch/handleMessage_test.go`
- Use table-driven tests following Go conventions

### Testing Guidelines
- **Target Coverage**:
  - ~70% for business logic
  - 100% for helper functions
- **Test File Naming**: `*_test.go` in same package
- **Test Function Naming**: `TestFunctionName` or `Test_functionName` for unexported functions
- **Table-Driven Tests**: Preferred for testing multiple scenarios
- **Run Tests**: `go test ./... -v -cover`
- **Coverage Report**: `go test ./... -coverprofile=coverage.out && go tool cover -html=coverage.out`

## Future Development (From README)

The project is evolving toward structured agentic planning with:
- Step-based reasoning workflows
- DAG-style orchestration
- Prescribed planning actions: `api_call`, `db_query`, `web_search`, `reference_check`, `return_response`
- Live workflow feedback in Discord threads
