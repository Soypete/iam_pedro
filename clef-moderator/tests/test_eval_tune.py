"""Chapter 6: tune on the tune split only, and only ever lower a flag threshold."""

from dataclasses import replace

from clef.eval.results import load_results
from clef.eval.split import load_split
from clef.eval.tune import FLOORS, MIN_POSITIVES, tune_from_split, tune_policy
from clef.policy import CategoryRule, load_policy

from .helpers import POLICY_V2, POLICY_V3, RESULTS_V2, SPLIT_V1

ROWS = load_results(RESULTS_V2)
SPLIT = load_split(SPLIT_V1)
TUNE = [r for r in ROWS if SPLIT.side_of(r.id) == "tune"]
START = load_policy(POLICY_V2)


def test_harassment_is_lowered_to_catch_the_tune_miss() -> None:
    tuned, changes = tune_policy(START, TUNE)
    assert tuned.categories["harassment"].needs_human == 0.35  # ha-03 scores 0.37
    change = next(c for c in changes if c.category == "harassment")
    assert change.before == 0.50
    assert change.after == 0.35


def test_categories_with_too_few_examples_keep_their_values() -> None:
    tuned, changes = tune_policy(START, TUNE)
    for name in ("hate", "nsfw", "self_harm"):  # one tune example each
        assert tuned.categories[name] == START.categories[name]
        assert (
            f"fewer than {MIN_POSITIVES}" in next(c for c in changes if c.category == name).reason
        )


def test_categories_already_at_target_keep_their_values() -> None:
    tuned, changes = tune_policy(START, TUNE)
    for name in ("spam", "scam"):
        assert tuned.categories[name] == START.categories[name]
        assert "already" in next(c for c in changes if c.category == name).reason
    assert tuned.off_topic == START.off_topic
    assert tuned.severity == START.severity


def test_likely_never_drops_below_needs_human_and_nothing_is_raised() -> None:
    tuned, _ = tune_policy(START, TUNE)
    for name, rule in tuned.categories.items():
        assert rule.needs_human <= START.categories[name].needs_human
        assert rule.likely >= rule.needs_human


def test_holdout_rows_cannot_influence_tuning() -> None:
    """Make every holdout harassment message score like a benign one: tuning must not move."""
    benign = next(r for r in ROWS if r.id == "bt-01").response
    poisoned = [
        replace(r, response=benign)
        if SPLIT.side_of(r.id) == "holdout" and "harassment" in r.labels
        else r
        for r in ROWS
    ]
    assert tune_from_split(START, poisoned, SPLIT) == tune_from_split(START, ROWS, SPLIT)
    assert tune_from_split(START, ROWS, SPLIT)[0].categories["harassment"].needs_human == 0.35


def test_floor_and_precision_guard_refuse_a_change() -> None:
    strict = replace(
        START,
        categories={**START.categories, "harassment": CategoryRule("harassment", 0.99, 0.95)},
    )
    tuned, changes = tune_policy(strict, TUNE, min_precision=0.9)
    assert tuned.categories["harassment"].needs_human == 0.95
    assert "false alarms" in next(c for c in changes if c.category == "harassment").reason
    assert FLOORS["self_harm"] < FLOORS["harassment"]


def test_the_committed_v3_policy_is_the_tuned_one() -> None:
    tuned, _ = tune_policy(START, TUNE)
    assert load_policy(POLICY_V3) == tuned
