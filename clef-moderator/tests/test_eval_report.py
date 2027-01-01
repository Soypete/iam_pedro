"""Chapter 6: the report shows tune and holdout side by side, before and after."""

from clef.eval.report import build_report, render_markdown
from clef.eval.results import load_results
from clef.eval.split import load_split
from clef.policy import load_policy

from .helpers import POLICY_V2, POLICY_V3, RESULTS_V2, SPLIT_V1


def _report() -> str:
    report = build_report(
        load_results(RESULTS_V2),
        load_split(SPLIT_V1),
        load_policy(POLICY_V2),
        load_policy(POLICY_V3),
    )
    return render_markdown(report)


def test_table_has_both_splits_and_both_policies() -> None:
    text = _report()
    assert "| harassment | tune | 2 | 0.50 | 1 | 1 |" in text
    assert "| harassment | holdout | 2 | 0.35 | 1 | 1 |" in text  # ha-04 at 0.33 still missed
    assert "start (v2)" in text
    assert "tuned (v3)" in text


def test_message_level_summary() -> None:
    text = _report()
    assert "Any category, message level" in text
    assert "| holdout |" in text


def test_report_names_the_small_sample() -> None:
    assert "38 messages" in _report()
