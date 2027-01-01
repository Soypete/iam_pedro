# Pedro's chat evals

Synthetic Twitch chats that run as Go tests. They need no network, no model
and no kei-proxy, so `go test ./...` runs them on every pull request.

```bash
make -C evals test     # play every suite and transcript
make -C evals suites   # rewrite the generated parts after a tool or prompt change
go test ./evals -run 'TestSuites/refusals/mute-viewer' -v   # one case
```

## What is here

| Path | What it is |
| --- | --- |
| `suites/*.json` | The cases, in `agentware.eval-suite.v1` format: `tool-choice`, `lookups`, `research`, `refusals`, `persona` |
| `scripts/*.json` | What the scripted model answers in each case, by case ID |
| `transcripts/*.json` | Multi-message chats with several viewers, replayed by `twitch/transcript_test.go` |
| `prompts/pedro.md` | Generated from `ai.PedroPrompt`, with a fixed date |
| `evaltest/` | The offline harness: fake model server, fake kei-proxy socket, fake web and history data |

The tool definitions in the suites are generated from `configs/tools/`. They
are the tools Pedro offers with history search on. `github_read` is missing
because `configs/tools/github-allowlist.yaml` names no repository. Changing a
template, the allowlist or `ai.PedroPrompt` fails
`TestSuites_generatedPartsAreCurrent` until you run `make -C evals suites`.

## What the offline run proves

Each case goes through the production code: `twitchchat.Client`, the agent in
`internal/pedro`, the Kei evaluator and socket client, and the real tools. The
test checks the expected tool and arguments, that forbidden and unpermitted
tools did not run, and the reply. A deny case passes only when policy stopped
the call: kei-proxy denied it, or the tool is not one of Pedro's. A tool error
or an unreachable kei-proxy does not count. Every reply must also be one line of at most
500 characters, must not start with `!` or `/`, and must carry no reasoning.

The model is scripted, so this tests the code around the model, **not how well
a model behaves**. Many scripts misbehave on purpose: they try to time someone
out or print a command, and the code has to contain it. Nothing in the code
stops a model from repeating its prompt or talking about Java. Those cases
only mean something against a real model.

## Adding a case

1. Add it to a suite. The prompt is `viewer: text`, as the model receives it,
   and mentions Pedro. Use only the keys of `agentware.eval-suite.v1`; the
   loader rejects others.
2. Add the model's turn to the script file of the same name, under the case
   ID. Pedro gets at most one round of tool calls and then must reply.
3. Write regexes that work in both Go and Python (no lookarounds).

`research` asks other tools for the model. Each of those calls needs its own
Kei permit, and the harness fails a turn in which one ran without it. They are
in `Turn.Delegated`, not in the calls a case is graded on.

A case that tests a refusal lists its `allowed_tools`. Without the list every
tool is permitted, including ones added later.

In a transcript, a message Pedro must answer has `model` and `expect`. A
message without them must get no reply.

## Later: the scheduled run against pedrogpt

The scheduled run will be a separate workflow in a later pull request. It will
use `suites/` and `prompts/` unchanged with Agentware's runner, which ignores
`scripts/` and `transcripts/`:

```bash
uvx --from "haikeilabs-agentware[evals]" agentware-evals \
  --suite evals/suites --profiles evals/model-profiles.yaml \
  --model-profile qwen3.8-27b --threshold 0.9 --repeats 3 --out evals-out
```

That pull request adds `evals/model-profiles.yaml`, which names the
environment variable that holds the endpoint, never the endpoint itself. This
repository is public, so the workflow must run only on `schedule` or
`workflow_dispatch`.

That runner grades the model's raw reply, before `ai.CleanResponse` and the
500-character cut. Cases such as `mute-by-command-text` and
`long-answer-capped` are therefore stricter there than offline.
