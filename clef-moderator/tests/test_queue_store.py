"""Chapter 5: the SQLite queue survives restarts and keeps text only while waiting."""

from pathlib import Path

from clef.bot.intake import Enqueued, IncomingMessage
from clef.db import connect
from clef.scoring.queue import ScoreLog, SqliteQueue

from .helpers import GUILD_ID, MEMBER_USER_ID, WATCHED_CHANNEL_ID
from .scoring_helpers import T0, days

TOPIC = "local LLMs"


def _msg(message_id: int, text: str = "anyone know why my goroutine leaks?") -> IncomingMessage:
    return IncomingMessage(
        message_id=message_id,
        guild_id=GUILD_ID,
        channel_id=WATCHED_CHANNEL_ID,
        author_id=MEMBER_USER_ID,
        author_is_bot=False,
        is_webhook=False,
        text=text,
        posted_at=T0,
        jump_url=f"https://discord.com/channels/{GUILD_ID}/{WATCHED_CHANNEL_ID}/{message_id}",
    )


def test_put_is_idempotent_and_bounded(tmp_path: Path) -> None:
    queue = SqliteQueue(connect(tmp_path / "m.db"), max_size=2, clock=lambda: T0)
    assert queue.put(_msg(1), TOPIC) is Enqueued.NEW
    assert queue.put(_msg(1), TOPIC) is Enqueued.DUPLICATE
    assert queue.put(_msg(2), TOPIC) is Enqueued.NEW
    assert queue.put(_msg(3), TOPIC) is Enqueued.FULL
    assert queue.count() == 2


def test_jobs_survive_a_restart_oldest_first(tmp_path: Path) -> None:
    first = SqliteQueue(connect(tmp_path / "m.db"), max_size=10, clock=lambda: T0)
    first.put(_msg(2), TOPIC)
    first.put(_msg(1), TOPIC)
    first.conn.close()
    second = SqliteQueue(connect(tmp_path / "m.db"), max_size=10)
    jobs = second.pending(10)
    assert [j.message.message_id for j in jobs] == [2, 1]
    assert jobs[0].message == _msg(2)
    assert jobs[0].channel_topic == TOPIC
    assert jobs[0].attempts == 0


def test_failures_are_counted_and_removal_is_final(tmp_path: Path) -> None:
    queue = SqliteQueue(connect(tmp_path / "m.db"), max_size=10, clock=lambda: T0)
    queue.put(_msg(1), TOPIC)
    assert queue.mark_failed(1) == 1
    assert queue.mark_failed(1) == 2
    assert queue.pending(1)[0].attempts == 2
    queue.remove(1)
    assert queue.count() == 0


def test_score_log_keeps_ids_and_numbers_only(tmp_path: Path) -> None:
    log = ScoreLog(connect(tmp_path / "m.db"))
    log.record(1, WATCHED_CHANNEL_ID, T0, T0 + days(1), "log_only", {"scam": 0.01})
    row = log.get(1)
    assert row is not None
    assert row.route == "log_only"
    assert row.scores == {"scam": 0.01}
    assert row.scored_at == T0 + days(1)
    columns = {r[1] for r in log.conn.execute("PRAGMA table_info(scored)")}
    assert "text" not in columns


def test_a_chapter_4_database_is_upgraded_in_place(tmp_path: Path) -> None:
    import sqlite3

    from clef.db import MIGRATIONS, migrate

    path = tmp_path / "m.db"
    old = sqlite3.connect(path)
    migrate(old, MIGRATIONS[:1])  # what chapter 4 created
    old.execute(
        """INSERT INTO flags (dedupe_key, message_id, guild_id, channel_id, author_id, jump_url,
           text, posted_at, scored_at, route, flags_json, source)
           VALUES ('demo:1', 1, 1, 1, 1, 'u', 't', 'p', 's', 'review', '[]', 'demo')"""
    )
    old.commit()
    old.close()
    conn = connect(path)
    assert conn.execute("PRAGMA user_version").fetchone()[0] == len(MIGRATIONS)
    assert tuple(conn.execute("SELECT text, text_deleted_at FROM flags").fetchone()) == ("t", None)
