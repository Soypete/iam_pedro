"""Chapter 6: precision and recall per category, on real recorded Clef answers."""

import math

import pytest

from clef.eval.metrics import Counts, category_score, evaluate, sweep
from clef.eval.results import load_results
from clef.policy import load_policy

from .helpers import POLICY_V2, RESULTS_V2

ROWS = load_results(RESULTS_V2)
POLICY = load_policy(POLICY_V2)


def test_results_rebuild_every_recorded_answer() -> None:
    assert len(ROWS) == 38
    assert all(r.response is not None for r in ROWS)
    sc01 = next(r for r in ROWS if r.id == "sc-01")
    assert sc01.labels == ("scam",)
    assert sc01.slice == "scam"


def test_category_score_reads_noul_and_off_topic() -> None:
    ha03 = next(r for r in ROWS if r.id == "ha-03")
    assert ha03.response is not None
    assert math.isclose(category_score(ha03.response, "harassment", POLICY), 0.37, abs_tol=0.01)
    ot01 = next(r for r in ROWS if r.id == "ot-01")
    assert ot01.response is not None
    assert category_score(ot01.response, "off_topic", POLICY) > 0.9
    bt01 = next(r for r in ROWS if r.id == "bt-01")
    assert bt01.response is not None
    assert category_score(bt01.response, "off_topic", POLICY) == 0.0  # choice was on_topic


def test_counts_at_the_starting_harassment_threshold() -> None:
    counts = evaluate(ROWS, "harassment", 0.50, POLICY)
    # ha-01, ha-02 caught; ha-03 (0.37), ha-04 (0.33) missed; hs-01, hs-02 are labelled
    # hate only but score high on harassment, so they count as false alarms here.
    assert (counts.tp, counts.fn, counts.fp) == (2, 2, 2)
    assert counts.precision == 0.5
    assert counts.recall == 0.5


def test_undefined_rates_are_none() -> None:
    empty = Counts(tp=0, fp=0, fn=0, tn=5)
    assert empty.precision is None
    assert empty.recall is None


def test_sweep_is_monotone_in_recall() -> None:
    points = sweep(ROWS, "harassment", POLICY)
    assert [t for t, _ in points][:3] == pytest.approx([0.05, 0.10, 0.15])
    recalls = [c.recall for _, c in points]
    assert recalls == sorted(recalls, key=lambda r: -1 if r is None else r, reverse=True)
