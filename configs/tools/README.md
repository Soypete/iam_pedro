# Pedro's chat tool templates

Each `*.json` file is a `kei.tool-definition/v1` call template that
`internal/pedro/tools` loads at startup. `github-allowlist.yaml` lists the
public repos `github_read` may read (empty: `github_read` is off).

- `binding.connector_id` must be `pedro-in-process`: the tools run inside
  the bot, and the loader registers them with kei-proxy as
  `harness_executor` tools (executor `pedro`).
- `permission` must be `<service>.<noun>.read`, where `<service>` is the
  template's `service`. **It is not sent to Kei yet**: today it only sets the
  operation class (`read`). How Kei should bind in-process tools, and whether
  a permission should map to a Kei capability, is an open question for the
  owner.
- `parameters` must be a closed object schema (`additionalProperties: false`).
