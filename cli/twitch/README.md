# PEDRO twitch bot
---

The AI chat bot that interacts with Twitch chat. It uses Oauth to connect to a twitch account and listen to chat messages. It uses the OpenAI API to generate responses to chat messages. It can also send messages to the chat.


## Build  

We use go build command to build. It is packaged and distributed as a docker image. The docker image is built using the Dockerfile in the cli/twitch directory of the project. The docker image is built using the following command:

```
docker build -t pedro-twitch:latest -f cli/twitch/twitchbot.Dockerfile .
```
This is built using Github Actions.


## Run
The following need to be specified at Runtime:

```
docker run pedro-twitch -e OP_SERVICE_ACCOUNT ${1password_service_account} -e LLAMA_CPP_PATH ${tailscale_serve_address} -e TWITCH_ID ${twitch_clientID} -p 6060:6060
```

The twitch ID needs to be available in plain text as it is used in the redirect URL for the twitch oauth. So this cannot be read in via the 1password secret manager. The LLAMA_CPP_PATH is the path to the openAI endpoints. This is the local path of the self hosted server. The password_service_account is the credential used to read in all secrets from the secret manager and should passed in at run time. IT is the only secret in your environment and can be easily rotated if needed. 


```
```


## Model

Chat uses the model and endpoint of the agent's Kei model profile when
`KEI_RUNTIME_SOCKET_PATH` and `KEI_RUNTIME_TOKEN` are set. `-model` (or
`MODEL`) and `LLAMA_CPP_PATH` are the fallback when the profile cannot be
used, so keep them set. `-modelRefreshInterval` (default `5m`) sets how often
the profile is re-read. Profiles that need a credential are not supported:
Pedro sends no API key.

FAQ and moderation do not use the profile. They need `MODEL` (or `-model`)
and `LLAMA_CPP_PATH`; the bot exits at startup if either is missing while
FAQ or moderation is on.

## Chat tools

Pedro's chat tools are JSON call templates in `configs/tools/`, loaded at
startup and registered with kei-proxy. Every call is authorized by Kei; if
kei-proxy is unreachable the tools are denied and Pedro still chats. All
tools are read-only.

| Tool | Reads | Configure |
|---|---|---|
| `web_search` | DuckDuckGo | always on |
| `info_lookup` | `configs/info/*.yaml` | `-infoDir` |
| `github_read` | public repos on the allowlist (unauthenticated API) | `-githubAllowlistFile`; ships empty, which denies every repo and leaves `github_read` out |
| `history_search` | this channel's live chat (Redis), then archived summaries (Postgres) | on when an embeddings server is configured (see below); `REDIS_URL` adds the live store; `EMBEDDINGS_MODEL` picks the model |

`history_search` embeds the query with the OpenAI-compatible server at
`HISTORY_EMBEDDINGS_URL`. When that is unset it uses `EMBEDDINGS_PATH`, the
same embeddings server (pedro-embeddings, e.g. `http://host:8081`) the FAQ
service uses, so one variable normally configures both. `/v1` is appended
when missing, as for `LLAMA_CPP_PATH`. With neither set, `history_search` is
off. Set `HISTORY_EMBEDDINGS_URL` only to point history at a different
embeddings server than FAQ.

`-toolsDir` points at the templates (default `configs/tools`). The image
copies `configs/tools` and `configs/info` to `/app/configs/`.
