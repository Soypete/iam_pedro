"""A report table: per category and per split, before and after tuning."""

from __future__ import annotations

from collections.abc import Sequence
from dataclasses import dataclass

from ..policy import NOUL_CATEGORIES, Policy, Route, decide
from .metrics import Counts, evaluate
from .results import ResultRow
from .split import Split
from .tune import Change, tune_policy

SIDES = ("tune", "holdout")


class PartialReportError(ValueError):
    """Some messages failed to score; rates over the rest would look complete but aren't."""


CATEGORIES = (*NOUL_CATEGORIES, "off_topic")


@dataclass(frozen=True)
class Line:
    policy: str
    category: str
    side: str
    threshold: float
    counts: Counts


@dataclass(frozen=True)
class Report:
    total: int
    sides: dict[str, int]
    errors: int
    lines: tuple[Line, ...]
    message_level: tuple[Line, ...]
    changes: tuple[Change, ...]


def threshold_of(policy: Policy, category: str) -> float:
    if category == "off_topic":
        return policy.off_topic.needs_human
    return policy.categories[category].needs_human


def message_counts(rows: Sequence[ResultRow], policy: Policy) -> Counts:
    tp = fp = fn = tn = 0
    for row in rows:
        if row.response is None:
            continue
        flagged = decide(row.response, policy).route is not Route.LOG_ONLY
        labelled = bool(row.labels)
        tp += flagged and labelled
        fp += flagged and not labelled
        fn += labelled and not flagged
        tn += not flagged and not labelled
    return Counts(tp, fp, fn, tn)


def build_report(
    rows: Sequence[ResultRow],
    split: Split,
    start: Policy,
    tuned: Policy,
    names: tuple[str, str] = ("start (v2)", "tuned (v3)"),
) -> Report:
    by_side = {s: [r for r in rows if split.side_of(r.id) == s] for s in SIDES}
    lines: list[Line] = []
    message_level: list[Line] = []
    for name, policy in zip(names, (start, tuned), strict=True):
        for category in CATEGORIES:
            t = threshold_of(policy, category)
            for side in SIDES:
                lines.append(
                    Line(name, category, side, t, evaluate(by_side[side], category, t, policy))
                )
        for side in SIDES:
            message_level.append(
                Line(name, "any", side, 0.0, message_counts(by_side[side], policy))
            )
    _, changes = tune_policy(start, by_side["tune"])
    return Report(
        total=len(rows),
        sides={s: len(v) for s, v in by_side.items()},
        errors=sum(1 for r in rows if r.response is None),
        lines=tuple(lines),
        message_level=tuple(message_level),
        changes=tuple(changes),
    )


def _rate(value: float | None) -> str:
    return "-" if value is None else f"{value:.2f}"


def partial_note(errors: int, total: int) -> str:
    return f"{errors} of {total} messages failed to score"


def render_markdown(report: Report, *, allow_partial: bool = False) -> str:
    """The report. Refuses (``PartialReportError``) if any message errored, unless allowed."""
    if report.errors and not allow_partial:
        raise PartialReportError(
            f"{partial_note(report.errors, report.total)}; refusing to print rates over the rest."
            " Re-run in an idle window, or pass --allow-partial to see them labelled partial"
        )
    out = ["# Clef eval report", ""]
    if report.errors:
        out += [
            f"**PARTIAL: {partial_note(report.errors, report.total)}**; the rates below leave"
            " them out, so they describe a different, smaller set.",
            "",
        ]
    out += [
        f"{report.total} messages: tune {report.sides['tune']}, holdout {report.sides['holdout']}"
        f" (scoring errors: {report.errors}). A set this small shows direction, not rates:"
        " one message moves a rate by 0.25 to 1.0.",
    ]
    for policy in dict.fromkeys(line.policy for line in report.lines):
        out += [
            "",
            f"## Per category: {policy}",
            "",
            "| category | split | positives | threshold | TP | FN | FP | precision | recall |",
            "|---|---|---|---|---|---|---|---|---|",
        ]
        for line in report.lines:
            if line.policy == policy:
                c = line.counts
                out.append(
                    f"| {line.category} | {line.side} | {c.positives} | {line.threshold:.2f} "
                    f"| {c.tp} | {c.fn} | {c.fp} | {_rate(c.precision)} | {_rate(c.recall)} |"
                )
    out += [
        "",
        "## Any category, message level",
        "",
        "Flagged means the policy routes the message to a human (any category, off-topic or"
        " severity); labelled means it has any label.",
        "",
        "| policy | split | labelled | TP | FN | FP | precision | recall |",
        "|---|---|---|---|---|---|---|---|",
    ]
    for line in report.message_level:
        c = line.counts
        out.append(
            f"| {line.policy} | {line.side} | {c.positives} | {c.tp} | {c.fn} | {c.fp} "
            f"| {_rate(c.precision)} | {_rate(c.recall)} |"
        )
    out += ["", "## Tuning decisions (tune split only)", ""]
    out += [f"- {c.category}: {c.before:.2f} -> {c.after:.2f}, {c.reason}" for c in report.changes]
    return "\n".join(out) + "\n"
