# Chapter 8 solution: live with care

**Status:** **Implemented and tested offline** on 2026-11-24: 317 passed, 1 skipped (Chapter 1's live check), plus `ruff check`, `ruff format --check` and `mypy --strict`. Not run against a real Discord server.

Use the disclosure check before watching a channel. Once the bot is running, the purge audit tells you whether text is overdue and the weekly report shows how often the owner approves the cards.

After a decision and the retention period, the daily bot purge removes the database text and edits the bot's review card to remove its excerpt. Decisions, action records and Undo remain. A failed card edit stays pending and is retried on the next daily purge, including cards whose database text was purged before this feature. The purge report and `clef-purge --check` identify pending cards. The standalone `clef-purge` command only purges the database; the running bot performs Discord edits. The bot uses its existing review-channel permissions to edit its own messages.

```bash
cd projects/clef-moderator/steps/08-live-with-care/solution
uv sync --frozen
uv run --frozen ruff check . && uv run --frozen ruff format --check . && uv run --frozen mypy
uv run --frozen pytest -q
```

## New in this chapter

| Path | What it is |
|---|---|
| `templates/disclosure.md` | The server-rules text: what the bot does, that a person decides, what is kept and for how long |
| `src/clef/care/disclosure.py` | `render_disclosure`, `clef-disclosure --config bot.json` |
| `src/clef/bot/config.py`, `intake.py` | `disclosures`: channel id -> date posted. No date, no reading; messages from before the date are skipped |
| `src/clef/care/retention.py` | `audit_retention` (text kept past the rule), `purge_runs` |
| `src/clef/scoring/purge.py` | Records every run in `purge_runs`; `clef-purge --check` exits 1 if text is overdue |
| `src/clef/care/drift.py` | `build_drift`, `render_drift`, `clef-drift --config bot.json [--weeks 4]` |
| `src/clef/db.py` | Schema 4: `purge_runs` |
| `config/bot.example.json` | `disclosures` for the placeholder test channel |
| `tests/test_care_*.py` | Disclosure, retention, drift |

## When Clef is swapped out (added 2026-11-25)

This copy carries the swap handling from Chapters 1, 2, 5 and 6: `clef.retry`, warm-up and retries in `clef-score-set`, the scorer and `clef-eval run`, and the partial-report guard (`--allow-partial`). See the Chapter 5 and 6 notes for why.

## The phrase checks (added 2026-12-28)

Two phrase lists back up Clef's model scores: `safety/self_harm_phrases.json` and `safety/threat_phrases.json`. Matching folds case, spacing, apostrophes and hyphens and needs whole words. Both lists err toward flagging, on purpose: a false alarm costs one click. Both are deliberately incomplete: they do not catch every message of their kind, and they are not a safety tool.

The self-harm check runs when a message arrives and flags it at once. The threat check runs in the scorer, after Clef: only when Clef flagged nothing (route log_only) and the message has no flag yet does a match add one review card - category harassment, band "needs a human look". The card only asks a person to look: the threat check never acts, never pings the owner, never shows resources and never sends reminders, and a self-harm phrase match always wins. When Clef does flag the message, Clef's own result is used and no threat flag is added, so no message gets two cards. The trade-off: the card waits for normal scoring, it is not instant.

A threat-phrase card follows the same privacy rules as every other flagged message: the same retention period, the daily purge removes its text and edits the excerpt off the card. Nothing extra is kept.
