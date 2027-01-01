# Pedro's chat tool templates

Each `*.json` file is a `kei.tool-definition/v1` call template that
`internal/pedro/tools` loads at startup. `github-allowlist.yaml` lists the
public repos `github_read` may read (empty: `github_read` is off).

- `binding.connector_id` must be `pedro-in-process`: the tools run inside
  the bot, and the loader registers them with kei-proxy as
  `harness_executor` tools (executor `pedro`).
- `permission` must be `<service>.<noun>.read`, where `<service>` is the
  template's `service`. **It is not sent to Kei yet**: today it only sets the
  operation class (`read`). Owner decision (2026-12-31): in Phase 3.6 each
  tool's permission maps to its own Kei capability/permit. Until then no
  mapping exists in code.
- `parameters` must be a closed object schema (`additionalProperties: false`).

`research` asks several of the other tools at the same time. It needs its own
Kei permit, **and** each tool it asks needs its own as well: a source without
one is skipped and reported as unavailable. The bot removes the parameters of
sources it does not offer. Its `info_topic` and `github_kind` enums must match
`info_lookup`'s `topic` and `github_read`'s `kind`.

`history_search` is on wherever an embeddings server is configured:
`HISTORY_EMBEDDINGS_URL`, else `EMBEDDINGS_PATH` (owner decision,
2026-12-31: on by default wherever `EMBEDDINGS_PATH` is set). See
`cli/twitch/README.md`.
