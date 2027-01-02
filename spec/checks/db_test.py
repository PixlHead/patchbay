#!/usr/bin/env python3
"""Applies 000_roles.sql and the migrations to a scratch database and exercises
every statement in queries.sql against it, as the roles the engine would use."""

import asyncio, json, re, secrets, subprocess, sys, uuid, time
from datetime import timedelta, datetime, timezone
from decimal import Decimal

import asyncpg

import os
DB_DIR = os.environ.get("DB_DIR", "/home/claude/spec/db")
DB = "wf_test"
OWNER_PW = secrets.token_hex(12)
ENGINE_PW = secrets.token_hex(12)

results = []


def psql_super(*args):
    cmd = ["runuser", "-u", "postgres", "--", "psql", "-q", "-v", "ON_ERROR_STOP=1", *args]
    r = subprocess.run(cmd, capture_output=True, text=True)
    if r.returncode != 0:
        raise SystemExit(f"psql failed: {' '.join(args)}\n{r.stdout}\n{r.stderr}")
    return r.stdout


def setup_database():
    psql_super("-d", "postgres", "-c", f"DROP DATABASE IF EXISTS {DB}")
    for role in ("wf_engine", "wf_owner", "engine_app"):
        psql_super("-d", "postgres", "-c", f"DROP ROLE IF EXISTS {role}")
    psql_super("-d", "postgres", "-v", f"db={DB}", "-v", f"owner_password={OWNER_PW}",
               "-v", f"engine_password={ENGINE_PW}", "-f", f"{DB_DIR}/000_roles.sql")
    env = {"PGPASSWORD": OWNER_PW, "PATH": "/usr/bin:/bin"}
    for name in ("001_init.sql", "002_approvals.sql"):
        r = subprocess.run(["psql", "-q", "-v", "ON_ERROR_STOP=1", "-h", "127.0.0.1", "-U", "wf_owner",
                            "-d", DB, "-f", f"{DB_DIR}/{name}"], capture_output=True, text=True, env=env)
        if r.returncode != 0:
            raise SystemExit(f"{name} failed as wf_owner:\n{r.stdout}\n{r.stderr}")


def load_queries():
    text = open(f"{DB_DIR}/queries.sql").read()
    out = {}
    parts = re.split(r"^-- name: (\w+) :(one|many|exec)\s*$", text, flags=re.M)
    for i in range(1, len(parts), 3):
        name, kind, body = parts[i], parts[i + 1], parts[i + 2]
        lines = [l for l in body.splitlines() if not l.strip().startswith("--")]
        sql = "\n".join(lines).strip()
        # drop section banners that follow the statement
        sql = sql.split(";")[0].strip()
        assert name not in out, f"duplicate query name {name}"
        out[name] = (kind, sql)
    return out


Q = load_queries()


async def connect(user, pw):
    c = await asyncpg.connect(host="127.0.0.1", user=user, password=pw, database=DB)
    await c.set_type_codec("jsonb", encoder=json.dumps, decoder=json.loads, schema="pg_catalog")
    return c


async def engine():
    return await connect("wf_engine", ENGINE_PW)


async def owner():
    return await connect("wf_owner", OWNER_PW)


async def q(conn, name, *args):
    kind, sql = Q[name]
    if kind == "one":
        return await conn.fetchrow(sql, *args)
    if kind == "many":
        return await conn.fetch(sql, *args)
    return await conn.execute(sql, *args)


def check(name, cond, detail=""):
    results.append((name, bool(cond), detail))
    mark = "ok  " if cond else "FAIL"
    print(f"  {mark} {name}" + (f"  [{detail}]" if detail and not cond else ""))


async def raises(conn, sql, *args):
    """Returns the SQLSTATE raised by the statement, or None."""
    try:
        async with conn.transaction():
            await conn.execute(sql, *args)
    except asyncpg.PostgresError as e:
        return e.sqlstate
    return None


# ---------------------------------------------------------------- fixtures

class Fx:
    user = None
    version = None
    policy = None
    wf = "disk_cleanup"


async def fixtures(e):
    Fx.user = (await q(e, "InsertFirstUser", "admin"))["id"]
    check("there is a first user only once", await q(e, "InsertFirstUser", "someone") is None)
    await q(e, "UpsertWorkflow", Fx.wf)
    async with e.transaction():
        await q(e, "LockWorkflow", Fx.wf)
        row = await q(e, "InsertWorkflowVersion", Fx.wf, {"schema_version": "v1alpha1", "id": Fx.wf, "steps": []},
                      "sha-1", {}, Fx.user)
        await q(e, "SetCurrentVersion", Fx.wf, row["id"])
    Fx.version = row["id"]
    Fx.policy = await e.fetchval(
        "INSERT INTO policy_versions (version, document, created_by) VALUES (1, '{}', $1) RETURNING id", Fx.user)


ROOT = {}        # run id -> its top scope id
SCOPE_RUN = {}   # scope id -> run id


async def new_run(conn, status="running", dedupe=None, lane="default", priority=50, wf=None, trigger=None,
                  slot=None, error=None):
    rid = uuid.uuid4()
    row = await q(conn, "CreateRun", rid, wf or Fx.wf, Fx.version, Fx.policy, status, lane, priority, trigger,
                  dedupe, slot, {}, Fx.user, error)
    if not row:
        return None
    if status == "running":
        sid = uuid.uuid4()
        await q(conn, "CreateScope", sid, rid, None, "", None)
        ROOT[rid] = sid
        SCOPE_RUN[sid] = rid
    return rid


async def new_scope(conn, run, parent_step, path, vars_=None):
    sid = uuid.uuid4()
    await q(conn, "CreateScope", sid, run, parent_step, path, vars_)
    SCOPE_RUN[sid] = run
    return sid


async def new_step(conn, where, key, path=None, kind="node", node="ssh.exec", status="queued",
                   waiting_for=None, rerun_safe=False, max_attempts=1, timeout=None, lane="default",
                   priority=50, input_=None):
    """where: a run id (its top scope is used) or a scope id."""
    scope = ROOT.get(where, where)
    run = SCOPE_RUN[scope]
    sid = uuid.uuid4()
    if kind not in ("node", "tool_call"):
        node = None
    await q(conn, "InsertStep", sid, scope, run, key, path or key, kind, node, "0.1.0" if node else None,
            status, waiting_for, rerun_safe, max_attempts, timeout, lane, priority, input_)
    return sid


async def clear_queue(conn):
    """Cancel anything left over from an earlier test so each test sees its own jobs only."""
    await conn.execute("UPDATE steps SET status='canceled', waiting_for=NULL, finished_at=now() "
                       "WHERE status IN ('pending','queued','waiting')")
    await conn.execute("UPDATE steps SET status='canceled', finished_at=now() WHERE status='running'")


# ---------------------------------------------------------------- tests

async def t_prepare_all(e):
    print("Every statement in queries.sql parses and type-checks")
    bad = []
    for name, (kind, sql) in Q.items():
        try:
            await e.prepare(sql)
        except asyncpg.PostgresError as ex:
            bad.append(f"{name}: {ex}")
    check(f"{len(Q)} statements prepared", not bad, "; ".join(bad))


async def t_append_only(e, o):
    print("Append-only log and immutable versions")
    await q(e, "AppendEvent", "test.event", None, None, None, "engine", None, {"n": 1})
    check("engine can append an event", await e.fetchval("SELECT count(*) FROM events WHERE type='test.event'") == 1)
    for table, upd in (("events", "UPDATE events SET type='x'"),
                       ("workflow_versions", "UPDATE workflow_versions SET sha256='x'"),
                       ("policy_versions", "UPDATE policy_versions SET document='{\"a\":1}'")):
        check(f"engine role: UPDATE {table} refused (no privilege)", await raises(e, upd) == "42501")
        check(f"engine role: DELETE {table} refused (no privilege)", await raises(e, f"DELETE FROM {table}") == "42501")
        check(f"engine role: TRUNCATE {table} refused (no privilege)",
              await raises(e, f"TRUNCATE {table} CASCADE") == "42501")
        check(f"owner: UPDATE {table} refused by trigger", await raises(o, upd) == "23001")
        check(f"owner: DELETE {table} refused by trigger", await raises(o, f"DELETE FROM {table}") == "23001")
        check(f"owner: TRUNCATE {table} refused by trigger", await raises(o, f"TRUNCATE {table} CASCADE") == "23001")
    check("rows still there", await e.fetchval("SELECT count(*) FROM events WHERE type='test.event'") == 1
          and await e.fetchval("SELECT count(*) FROM workflow_versions") == 1)
    check("engine role cannot create tables", await raises(e, "CREATE TABLE sneaky (x int)") == "42501")
    check("engine role cannot disable the trigger",
          await raises(e, "ALTER TABLE events DISABLE TRIGGER events_append_only") == "42501")
    check("engine role cannot drop the table", await raises(e, "DROP TABLE events") == "42501")


async def t_event_partitions(e, o):
    print("Event log by month")
    this = await e.fetchval("SELECT 'events_' || to_char(now() AT TIME ZONE 'UTC', 'YYYY_MM')")
    parts = [r["relname"] for r in await o.fetch(
        "SELECT c.relname FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid "
        "WHERE i.inhparent = 'events'::regclass ORDER BY 1")]
    check("the migration made this month and the next three", len(parts) == 4 and parts[0] == this, str(parts))
    check("new events land in this month's partition",
          await o.fetchval(f"SELECT count(*) FROM {this} WHERE type='test.event'") == 1)
    check("engine role cannot read or change a partition directly",
          await raises(e, f"UPDATE {this} SET type='x'") == "42501"
          and await raises(e, f"DELETE FROM {this}") == "42501"
          and await raises(e, f"TRUNCATE {this}") == "42501"
          and await raises(e, f"DROP TABLE {this}") == "42501")
    check("owner: UPDATE and DELETE straight on a partition refused by the same trigger",
          await raises(o, f"UPDATE {this} SET type='x'") == "23001"
          and await raises(o, f"DELETE FROM {this}") == "23001")
    made = (await q(e, "EnsureEventPartitions", 6))["created"]
    again = (await q(e, "EnsureEventPartitions", 6))["created"]
    check("the engine can add the months ahead, and asking twice adds nothing", made == 3 and again == 0,
          f"{made} {again}")
    conns = [await engine() for _ in range(4)]
    rs = await asyncio.gather(*[q(c, "EnsureEventPartitions", 8) for c in conns], return_exceptions=True)
    for c in conns:
        await c.close()
    check("four engines asking at once: no errors, each month made once",
          all(not isinstance(r, Exception) for r in rs) and sum(r["created"] for r in rs) == 2, str(rs))
    check("asking for an absurd number of months is refused",
          await raises(e, "SELECT ensure_event_partitions(500)") == "P0001")
    last = await o.fetchval("SELECT max(c.relname) FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid "
                            "WHERE i.inhparent = 'events'::regclass")
    trig = await o.fetchval("SELECT count(*) FROM pg_trigger WHERE tgrelid = $1::regclass "
                            "AND tgname = 'events_append_only'", last)
    idx = await o.fetchval("SELECT count(*) FROM pg_indexes WHERE tablename = $1", last)
    check("a month added later has the append-only trigger and all three indexes", trig == 1 and idx == 3,
          f"{last}: trigger {trig}, indexes {idx}")
    check("the engine role cannot drop a month",
          await raises(e, "SELECT drop_events_month('2025-01-01')") == "42501")
    check("an event dated in a month with no partition is refused, not misfiled",
          await raises(o, "INSERT INTO events (at, type, actor_type) VALUES ('2020-06-01', 'old', 'engine')") == "23514")

    await o.execute("CREATE TABLE events_2025_01 PARTITION OF events "
                    "FOR VALUES FROM ('2025-01-01 00:00:00+00') TO ('2025-02-01 00:00:00+00')")
    old_run = uuid.uuid4()
    for d in ("2025-01-03", "2025-01-17", "2025-01-31 23:59:59+00"):
        await o.execute("INSERT INTO events (at, type, run_id, actor_type) VALUES ($1::timestamptz, 'old.event', $2, 'engine')",
                        datetime.fromisoformat(d.replace(" 23:59:59+00", "T23:59:59+00:00")).replace(tzinfo=timezone.utc)
                        if "+" not in d else datetime(2025, 1, 31, 23, 59, 59, tzinfo=timezone.utc), old_run)
    before = await e.fetchval("SELECT count(*) FROM events")
    check("old events are read through the one events table", len(await q(e, "RunHistory", old_run)) == 3)
    check("the current month cannot be dropped", await raises(o, "SELECT drop_events_month(current_date)") == "P0001")
    check("a month that does not exist cannot be dropped",
          await raises(o, "SELECT drop_events_month('2019-03-01')") == "P0001")
    n = await o.fetchval("SELECT drop_events_month('2025-01-15')")
    marker = await e.fetchrow("SELECT actor_type, actor_id, data FROM events WHERE type='log.month_dropped'")
    check("the owner drops a finished month; its three events are gone", n == 3
          and len(await q(e, "RunHistory", old_run)) == 0
          and await o.fetchval("SELECT to_regclass('public.events_2025_01') IS NULL"))
    check("the log records that the month was dropped, by whom, and how many events",
          marker is not None and marker["actor_type"] == "operator" and marker["actor_id"] == "wf_owner"
          and marker["data"] == {"month": "2025-01", "events": 3}, str(marker and dict(marker)))
    check("every other event is still there", await e.fetchval("SELECT count(*) FROM events") == before - 3 + 1)


async def t_dedupe(e):
    print("Dedupe key: one run per schedule slot")
    key = "sched:disk_cleanup:nightly:2026-12-18T02:00:00Z"
    a = await new_run(e, dedupe=key)
    b = await new_run(e, dedupe=key)
    check("first insert creates the run", a is not None)
    check("second insert with the same key returns no row", b is None)
    check("exactly one run has the key", await e.fetchval("SELECT count(*) FROM runs WHERE dedupe_key=$1", key) == 1)
    c1, c2 = await engine(), await engine()
    key2 = "hook:disk_cleanup:disk_alert:delivery-77"
    r = await asyncio.gather(new_run(c1, dedupe=key2), new_run(c2, dedupe=key2))
    check("two connections racing on one key: one wins", sum(x is not None for x in r) == 1)
    await c1.close(); await c2.close()


async def t_claim_concurrent(e):
    print("Claiming: two workers never get the same job")
    await clear_queue(e)
    run = await new_run(e)
    s1 = await new_step(e, run, "a")
    s2 = await new_step(e, run, "b")
    w1, w2, w3 = await engine(), await engine(), await engine()
    t1 = w1.transaction(); await t1.start()
    got1 = await q(w1, "ClaimStep", "w1", ["default"])
    t2 = w2.transaction(); await t2.start()
    t0 = time.monotonic()
    got2 = await asyncio.wait_for(q(w2, "ClaimStep", "w2", ["default"]), timeout=3)
    waited = time.monotonic() - t0
    got3 = await asyncio.wait_for(q(w3, "ClaimStep", "w3", ["default"]), timeout=3)
    check("worker 1 gets a job", got1 is not None)
    check("worker 2 gets the other job while worker 1's claim is still uncommitted",
          got2 is not None and got2["id"] != got1["id"], f"{got1 and got1['id']} {got2 and got2['id']}")
    check("worker 2 did not wait for worker 1", waited < 1.0, f"{waited:.2f}s")
    check("worker 3 finds nothing and does not wait", got3 is None)
    await t1.commit(); await t2.commit()
    check("both jobs running, attempt 1",
          await e.fetchval("SELECT count(*) FROM steps WHERE id = ANY($1::uuid[]) AND status='running' AND attempt=1",
                           [s1, s2]) == 2)
    for c in (w1, w2, w3):
        await c.close()


async def t_claim_stress(e):
    print("Claiming under load: 300 jobs, 6 workers")
    await clear_queue(e)
    run = await new_run(e)
    ids = [await new_step(e, run, f"s{i}") for i in range(300)]
    claimed = []

    async def worker(n):
        c = await engine()
        mine = []
        while True:
            row = await q(c, "ClaimStep", f"w{n}", ["default"])
            if row is None:
                break
            mine.append(row["id"])
            await q(c, "CompleteStep", row["id"], f"w{n}", row["attempt"], {"ok": True}, None, None, None)
        await c.close()
        return mine

    per_worker = await asyncio.gather(*[worker(n) for n in range(6)])
    for m in per_worker:
        claimed.extend(m)
    check("every job claimed", set(claimed) == set(ids), f"{len(set(claimed))} of {len(ids)}")
    check("no job claimed twice", len(claimed) == len(set(claimed)), f"{len(claimed)} claims")
    check("all 300 succeeded with attempt 1",
          await e.fetchval("SELECT count(*) FROM steps WHERE run_id=$1 AND status='success' AND attempt=1", run) == 300)
    check("work was shared between workers", sum(1 for m in per_worker if m) >= 2,
          str([len(m) for m in per_worker]))


async def t_claim_order(e):
    print("Claim order: priority, due time, lanes")
    await clear_queue(e)
    run = await new_run(e)
    low = await new_step(e, run, "low", priority=10)
    high = await new_step(e, run, "high", priority=90)
    timed = await new_step(e, run, "timed", lane="timed", priority=50)
    later = await new_step(e, run, "later", priority=100)
    await e.execute("UPDATE steps SET run_at = now() + interval '1 hour' WHERE id=$1", later)
    r = await q(e, "ClaimStep", "reserved", ["timed"])
    check("a worker reserved for the timed lane takes only timed work", r and r["id"] == timed)
    check("and then finds nothing, although other work is queued", await q(e, "ClaimStep", "reserved", ["timed"]) is None)
    r1 = await q(e, "ClaimStep", "w", ["default", "timed"])
    r2 = await q(e, "ClaimStep", "w", ["default", "timed"])
    r3 = await q(e, "ClaimStep", "w", ["default", "timed"])
    check("higher priority first", r1 and r1["id"] == high)
    check("then lower priority", r2 and r2["id"] == low)
    check("a job scheduled for later is not claimed early, whatever its priority", r3 is None)
    a = await new_step(e, run, "fifo_a"); b = await new_step(e, run, "fifo_b")
    await e.execute("UPDATE steps SET run_at = now() - interval '5 seconds' WHERE id=$1", b)
    r4 = await q(e, "ClaimStep", "w", ["default"])
    check("same priority: the one due first goes first", r4 and r4["id"] == b)


async def t_fencing(e):
    print("A late result from a presumed-dead worker is dropped")
    await clear_queue(e)
    run = await new_run(e)
    s = await new_step(e, run, "job", rerun_safe=True)
    a = await q(e, "ClaimStep", "worker-a", ["default"])
    await e.execute("UPDATE steps SET last_ping = now() - interval '5 minutes' WHERE id=$1", s)
    reaped = await q(e, "ReapLostSteps", timedelta(seconds=30), 3)
    check("reaper put the job back in the queue", len(reaped) == 1 and reaped[0]["status"] == "queued"
          and reaped[0]["lost_worker"] == "worker-a" and reaped[0]["restarts"] == 1)
    hb = await q(e, "Heartbeat", s, "worker-a", a["attempt"])
    check("worker A's heartbeat now returns no row", hb is None)
    b = await q(e, "ClaimStep", "worker-b", ["default"])
    check("worker B claims it as attempt 2", b and b["id"] == s and b["attempt"] == 2)
    late = await q(e, "CompleteStep", s, "worker-a", a["attempt"], {"from": "a"}, None, None, None)
    check("worker A's late result is rejected", late is None)
    check("job still running under worker B",
          await e.fetchval("SELECT status || ':' || worker_id FROM steps WHERE id=$1", s) == "running:worker-b")
    ok = await q(e, "CompleteStep", s, "worker-b", b["attempt"], {"from": "b"}, None, None, None)
    check("worker B's result is accepted", ok is not None)
    check("stored output is worker B's", (await e.fetchval("SELECT output FROM steps WHERE id=$1", s)) == {"from": "b"})
    # the reaper and a result arriving at the same instant
    s3 = await new_step(e, run, "job3", rerun_safe=True)
    d = await q(e, "ClaimStep", "worker-d", ["default"])
    await e.execute("UPDATE steps SET last_ping = now() - interval '5 minutes' WHERE id=$1", s3)
    rp, wk = await engine(), await engine()
    tr = rp.transaction(); await tr.start()
    reaped = await q(rp, "ReapLostSteps", timedelta(seconds=30), 3)
    task = asyncio.create_task(q(wk, "CompleteStep", s3, "worker-d", d["attempt"], {"late": True}, None, None, None))
    await asyncio.sleep(0.3)
    waiting = not task.done()
    await tr.commit()
    late = await asyncio.wait_for(task, timeout=3)
    check("reaper first, result a moment later: the result waits, then is rejected",
          len(reaped) == 1 and waiting and late is None
          and await e.fetchval("SELECT status FROM steps WHERE id=$1", s3) == "queued")
    d2 = await q(e, "ClaimStep", "worker-d2", ["default"])
    await e.execute("UPDATE steps SET last_ping = now() - interval '5 minutes' WHERE id=$1", s3)
    tw = wk.transaction(); await tw.start()
    done = await q(wk, "CompleteStep", s3, "worker-d2", d2["attempt"], {"in_time": True}, None, None, None)
    reaped = await asyncio.wait_for(q(rp, "ReapLostSteps", timedelta(seconds=30), 3), timeout=3)
    await tw.commit()
    check("result first, reaper a moment later: the reaper skips the step and the result stands",
          done is not None and len(reaped) == 0
          and await e.fetchval("SELECT status FROM steps WHERE id=$1", s3) == "success")
    await rp.close(); await wk.close()
    # same worker id, older attempt
    s2 = await new_step(e, run, "job2", rerun_safe=True)
    c1 = await q(e, "ClaimStep", "worker-c", ["default"])
    await e.execute("UPDATE steps SET last_ping = now() - interval '5 minutes' WHERE id=$1", s2)
    await q(e, "ReapLostSteps", timedelta(seconds=30), 3)
    c2 = await q(e, "ClaimStep", "worker-c", ["default"])
    stale = await q(e, "CompleteStep", s2, "worker-c", c1["attempt"], {"stale": True}, None, None, None)
    check("same worker id but an older attempt number is rejected too", stale is None and c2["attempt"] == 2)


async def t_reaper(e):
    print("Reaper: what happens to jobs whose worker died")
    await clear_queue(e)
    run = await new_run(e)
    safe = await new_step(e, run, "safe", rerun_safe=True)
    unsafe = await new_step(e, run, "unsafe", rerun_safe=False)
    alive = await new_step(e, run, "alive", rerun_safe=True)
    worn = await new_step(e, run, "worn", rerun_safe=True)
    for _ in range(4):
        await q(e, "ClaimStep", "doomed", ["default"])
    await e.execute("UPDATE steps SET restarts = 3 WHERE id=$1", worn)
    await e.execute("UPDATE steps SET last_ping = now() - interval '2 minutes' WHERE id = ANY($1::uuid[])",
                    [safe, unsafe, worn])
    rows = {r["id"]: r for r in await q(e, "ReapLostSteps", timedelta(seconds=30), 3)}
    check("only the silent jobs are touched", set(rows) == {safe, unsafe, worn})
    st = {r["id"]: r for r in await e.fetch("SELECT id, status, restarts, worker_id, error, finished_at FROM steps "
                                            "WHERE run_id=$1", run)}
    check("safe node: back in the queue, restart counted", st[safe]["status"] == "queued" and st[safe]["restarts"] == 1
          and st[safe]["worker_id"] is None)
    check("unsafe node: failed with code worker_lost, not run again",
          st[unsafe]["status"] == "failed" and st[unsafe]["error"]["code"] == "worker_lost"
          and st[unsafe]["finished_at"] is not None)
    check("safe node that already hit the restart limit: failed", st[worn]["status"] == "failed")
    check("job with a fresh heartbeat: untouched", st[alive]["status"] == "running")
    check("running it again finds nothing new", len(await q(e, "ReapLostSteps", timedelta(seconds=30), 3)) == 0)


async def t_retry(e):
    print("Retries and backoff")
    await clear_queue(e)
    run = await new_run(e)
    s = await new_step(e, run, "flaky", max_attempts=3, rerun_safe=True)
    err = {"code": "http_503", "message": "busy", "retryable": True}
    c = await q(e, "ClaimStep", "w", ["default"])
    r = await q(e, "FailStep", s, "w", c["attempt"], err, True, timedelta(seconds=30))
    check("first failure goes back to the queue", r["status"] == "queued")
    check("not claimable before the backoff has passed", await q(e, "ClaimStep", "w", ["default"]) is None)
    await e.execute("UPDATE steps SET run_at = now() WHERE id=$1", s)
    c = await q(e, "ClaimStep", "w", ["default"])
    check("claimable after it, as attempt 2", c and c["attempt"] == 2)
    # lose this attempt to a dead worker: must not use up the retry budget
    await e.execute("UPDATE steps SET last_ping = now() - interval '5 minutes' WHERE id=$1", s)
    await q(e, "ReapLostSteps", timedelta(seconds=30), 3)
    c = await q(e, "ClaimStep", "w", ["default"])
    r = await q(e, "FailStep", s, "w", c["attempt"], err, True, timedelta(0))
    check("an attempt lost to a dead worker does not count against max_attempts",
          c["attempt"] == 3 and r["status"] == "queued")
    c = await q(e, "ClaimStep", "w", ["default"])
    r = await q(e, "FailStep", s, "w", c["attempt"], err, True, timedelta(0))
    check("third real failure is final", c["attempt"] == 4 and r["status"] == "failed")
    s2 = await new_step(e, run, "fatal", max_attempts=5, rerun_safe=True)
    c = await q(e, "ClaimStep", "w", ["default"])
    r = await q(e, "FailStep", s2, "w", c["attempt"], {"code": "bad_input", "retryable": False}, False, timedelta(0))
    check("an error marked not retryable fails at once, whatever attempts remain", r["status"] == "failed")
    # unsafe nodes run once
    check("a step whose node is unsafe cannot be stored with retries",
          await raises(e, Q["InsertStep"][1], uuid.uuid4(), ROOT[run], run, "unsafe_retry", "unsafe_retry", "node",
                       "ssh.exec", "0.1.0", "queued", None, False, 3, None, "default", 50, None) == "23514")
    check("nor given retries afterwards",
          await raises(e, "UPDATE steps SET max_attempts = 3 WHERE run_id=$1 AND NOT rerun_safe", run) in ("23514", None)
          and await e.fetchval("SELECT count(*) FROM steps WHERE NOT rerun_safe AND max_attempts > 1") == 0)
    s3 = await new_step(e, run, "unsafe_once", rerun_safe=False)
    c = await q(e, "ClaimStep", "w", ["default"])
    r = await q(e, "FailStep", s3, "w", c["attempt"], err, True, timedelta(0))
    check("an unsafe step that reports a retryable error still fails at once", c["id"] == s3 and r["status"] == "failed")
    check("and is not handed out again", await q(e, "ClaimStep", "w", ["default"]) is None)
    check("the rule is one named constraint, so relaxing it later is one line",
          await e.fetchval("SELECT count(*) FROM pg_constraint WHERE conname = 'steps_unsafe_runs_once'") == 1)


async def t_constraints(e):
    print("Constraints")
    await clear_queue(e)
    run = await new_run(e)
    step_a = await new_step(e, run, "a", status="pending")
    ins = ("INSERT INTO steps (id, scope_id, run_id, step_key, path, kind, node, status, waiting_for, worker_id) "
           "VALUES (gen_random_uuid(), (SELECT id FROM scopes WHERE run_id = $1 AND path = ''), $1, "
           "$2, $3, $4, $5, $6, $7, $8)")
    check("same step key twice in one scope refused", await raises(e, ins, run, "a", "other", "node", "x.y", "pending", None, None) == "23505")
    check("same path twice in one run refused", await raises(e, ins, run, "b", "a", "node", "x.y", "pending", None, None) == "23505")
    check("waiting without a reason refused", await raises(e, ins, run, "c", "c", "wait", None, "waiting", None, None) == "23514")
    check("a reason without waiting refused", await raises(e, ins, run, "d", "d", "wait", None, "pending", "timer", None) == "23514")
    check("running without a worker refused", await raises(e, ins, run, "e", "e", "node", "x.y", "running", None, None) == "23514")
    check("node step without a node refused", await raises(e, ins, run, "f", "f", "node", None, "pending", None, None) == "23514")
    check("unknown status refused", await raises(e, ins, run, "g", "g", "node", "x.y", "exploded", None, None) == "23514")
    check("unknown kind refused", await raises(e, ins, run, "h", "h", "teleport", None, "pending", None, None) == "23514")
    sc = "INSERT INTO scopes (id, run_id, parent_step_id, path) VALUES (gen_random_uuid(), $1, $2, $3)"
    check("a second top scope for one run refused", await raises(e, sc, run, None, "") == "23505")
    check("a scope that no step opened must be the top or the on_failure scope",
          await raises(e, sc, run, None, "each[0]") == "23514")
    check("a scope opened by a step cannot take a reserved path",
          await raises(e, sc, run, step_a, "@on_failure") == "23514")
    check("the on_failure scope is accepted, once",
          await raises(e, sc, run, None, "@on_failure") is None
          and await raises(e, sc, run, None, "@on_failure") == "23505")
    check("a finished scope cannot be reopened",
          await raises(e, "UPDATE scopes SET status='canceled' WHERE run_id=$1 AND path='@on_failure'", run) is None
          and await raises(e, "UPDATE scopes SET status='running' WHERE run_id=$1 AND path='@on_failure'", run) == "23001")
    check("workflow id with capitals refused", await raises(e, "INSERT INTO workflows (id) VALUES ('Bad Id')") == "23514")
    check("priority outside 0-100 refused", await raises(e, "UPDATE runs SET priority = 101 WHERE id=$1", run) == "23514")


async def t_no_reopen_and_frozen_input(e):
    print("Finished stays finished; input is fixed once set")
    await clear_queue(e)
    run = await new_run(e)
    s = await new_step(e, run, "done", status="pending")
    check("queued with its input", await q(e, "QueueStep", s, {"command": "df -h"}) is not None)
    check("changing the input of a queued step refused",
          await raises(e, "UPDATE steps SET input = '{\"command\": \"rm -rf /\"}' WHERE id=$1", s) == "23001")
    c = await q(e, "ClaimStep", "w", ["default"])
    check("changing the input of a running step refused",
          await raises(e, "UPDATE steps SET input = '{}' WHERE id=$1", s) == "23001")
    await q(e, "CompleteStep", s, "w", c["attempt"], {}, None, None, None)
    check("a finished step cannot be queued again",
          await raises(e, "UPDATE steps SET status='queued' WHERE id=$1", s) == "23001")
    check("the worker still received the original input", c["input"] == {"command": "df -h"})
    await q(e, "FinishRun", run, "success", None, None)
    check("a finished run cannot be set running again",
          await raises(e, "UPDATE runs SET status='running' WHERE id=$1", run) == "23001")
    check("FinishRun on a finished run returns no row", await q(e, "FinishRun", run, "failed", None, None) is None)


async def t_approvals(e):
    print("Approvals")
    await clear_queue(e)
    run = await new_run(e)
    gated = await new_step(e, run, "cleanup", status="pending")
    appr = uuid.uuid4()
    inp = {"host": "db1", "command": "journalctl --vacuum-size=500M"}

    # all-or-nothing: the step, the request and the ping are one transaction
    try:
        async with e.transaction():
            await q(e, "HoldStepForApproval", gated, inp)
            await q(e, "InsertApproval", appr, gated, run, True, False, ["remote.exec"], ["admin"],
                    "Run a command on db1", {"node": "ssh.exec", "with": inp}, timedelta(hours=1), None, None)
            await q(e, "InsertNotification", "approval_requested", {"approval": str(appr)}, appr, run)
            raise RuntimeError("crash before commit")
    except RuntimeError:
        pass
    check("a crash mid-request leaves no half state",
          await e.fetchval("SELECT status FROM steps WHERE id=$1", gated) == "pending"
          and await e.fetchval("SELECT count(*) FROM approvals") == 0
          and await e.fetchval("SELECT count(*) FROM notifications") == 0)

    async with e.transaction():
        await q(e, "HoldStepForApproval", gated, inp)
        await q(e, "InsertApproval", appr, gated, run, True, False, ["remote.exec"], ["admin"],
                "Run a command on db1", {"node": "ssh.exec", "with": inp}, timedelta(hours=1), None, None)
        await q(e, "InsertNotification", "approval_requested", {"approval": str(appr)}, appr, run)
        await q(e, "AppendEvent", "approval.requested", run, run, gated, "engine", None, {"approval": str(appr)})
    check("step is waiting for approval, and a ping is queued",
          await e.fetchval("SELECT status || ':' || waiting_for FROM steps WHERE id=$1", gated) == "waiting:approval"
          and await e.fetchval("SELECT count(*) FROM notifications WHERE approval_id=$1 AND status='pending'", appr) == 1)
    check("a waiting step is not handed to a worker", await q(e, "ClaimStep", "w", ["default"]) is None)
    check("its input cannot be swapped while it waits",
          await raises(e, "UPDATE steps SET input = '{\"command\": \"rm -rf /\"}' WHERE id=$1", gated) == "23001")
    check("a second request for the same step refused",
          await raises(e, Q["InsertApproval"][1], uuid.uuid4(), gated, run, True, False, [], ["admin"], "again", {},
                       timedelta(hours=1), None, None) == "23505")

    stranger = uuid.uuid4()
    check("unknown user cannot decide", await q(e, "LockUser", "stranger") is None
          and await q(e, "DecideApproval", appr, "approved", stranger, None, False) is None)
    off = await e.fetchval("INSERT INTO users (username, disabled_at) VALUES ('old_admin', now()) RETURNING id")
    check("disabled user cannot decide", (await q(e, "LockUser", "old_admin"))["disabled"] is True
          and await q(e, "DecideApproval", appr, "approved", off, None, False) is None)
    check("only approved or denied are accepted as decisions",
          await q(e, "DecideApproval", appr, "canceled", Fx.user, None, False) is None)
    listed = await q(e, "ListPendingApprovals", 10)
    shown = await q(e, "GetApproval", appr)
    check("the request is listed, and shows the input of the step",
          [r["id"] for r in listed] == [appr] and shown["input"] == inp and shown["node"] == listed[0]["node"]
          and shown["status"] == "pending" and shown["overdue"] is False and shown["decided_by"] is None)
    check("nothing that is shown can change while it waits",
          await raises(e, "UPDATE steps SET node = 'ssh.other' WHERE id=$1", gated) == "23001"
          and await raises(e, "UPDATE steps SET status = 'pending', waiting_for = NULL WHERE id=$1", gated) == "23001"
          and await raises(e, "UPDATE approvals SET message = 'harmless' WHERE id=$1", appr) == "23001"
          and await raises(e, "UPDATE approvals SET expires_at = now() + interval '1 year' WHERE id=$1", appr) == "23001")
    check("only a tool call can be remembered",
          await raises(e, Q["DecideApproval"][1], appr, "approved", Fx.user, None, True) == "23514")
    d = await q(e, "DecideApproval", appr, "approved", Fx.user, "looks right", False)
    check("admin approves", d is not None and d["step_id"] == gated)
    check("a second decision does not count", await q(e, "DecideApproval", appr, "denied", Fx.user, None, False) is None)
    shown = await q(e, "GetApproval", appr)
    check("the decision names who made it, and cannot be changed",
          (shown["status"], shown["decided_by"], shown["comment"]) == ("approved", "admin", "looks right")
          and shown["decided_at"] == d["decided_at"]
          and await raises(e, "UPDATE approvals SET status = 'denied' WHERE id=$1", appr) == "23001"
          and await raises(e, "UPDATE approvals SET decided_by = $2 WHERE id=$1", appr, off) == "23001")
    rel = await q(e, "ReleaseApprovedStep", gated)
    check("approved node step goes to the queue", rel and rel["status"] == "queued")
    c = await q(e, "ClaimStep", "w", ["default"])
    check("the worker receives exactly the approved input", c and c["id"] == gated and c["input"] == inp)
    await q(e, "CompleteStep", gated, "w", c["attempt"], {}, None, None, None)

    # denial
    s2 = await new_step(e, run, "cleanup2", status="pending")
    a2 = uuid.uuid4()
    await q(e, "HoldStepForApproval", s2, inp)
    await q(e, "InsertApproval", a2, s2, run, False, True, [], ["admin"], "flow gate", {}, timedelta(hours=1), None, None)
    await q(e, "DecideApproval", a2, "denied", Fx.user, "no", False)
    rj = await q(e, "RejectStep", s2, "denied", "denied by admin: no")
    st = await e.fetchrow("SELECT status, error FROM steps WHERE id=$1", s2)
    check("denied step fails with code denied and never runs", rj is not None and st["status"] == "failed"
          and st["error"] == {"code": "denied", "message": "denied by admin: no", "retryable": False} and await q(e, "ClaimStep", "w", ["default"]) is None)

    # expiry
    s3 = await new_step(e, run, "cleanup3", status="pending")
    a3 = uuid.uuid4()
    await q(e, "HoldStepForApproval", s3, inp)
    await q(e, "InsertApproval", a3, s3, run, True, True, ["remote.exec"], ["admin"], "slow", {}, timedelta(seconds=0.5), None, None)
    check("not expired yet: the clock finds nothing", len(await q(e, "DueApprovals", 10)) == 0
          and await q(e, "ExpireApproval", a3) is None)
    await asyncio.sleep(0.6)
    check("approving after the deadline does not count",
          await q(e, "DecideApproval", a3, "approved", Fx.user, None, False) is None
          and (await q(e, "GetApproval", a3))["overdue"] is True
          and a3 not in [r["id"] for r in await q(e, "ListPendingApprovals", 10)])
    due = await q(e, "DueApprovals", 10)
    ex = await q(e, "ExpireApproval", a3)
    check("the clock marks it timed out, once", [r["id"] for r in due] == [a3] and ex["step_id"] == s3
          and await q(e, "ExpireApproval", a3) is None and len(await q(e, "DueApprovals", 10)) == 0)
    await q(e, "RejectStep", s3, "timed_out", "nobody answered in time")
    check("timed-out step fails with code timed_out",
          (await e.fetchval("SELECT error FROM steps WHERE id=$1", s3))["code"] == "timed_out")

    # approve and deny clicked at the same instant
    s5 = await new_step(e, run, "cleanup5", status="pending")
    a5 = uuid.uuid4()
    await q(e, "HoldStepForApproval", s5, inp)
    await q(e, "InsertApproval", a5, s5, run, True, False, [], ["admin"], "race", {}, timedelta(hours=1), None, None)
    c1, c2 = await engine(), await engine()
    t1 = c1.transaction(); await t1.start()
    r1 = await q(c1, "DecideApproval", a5, "approved", Fx.user, None, False)
    task = asyncio.create_task(q(c2, "DecideApproval", a5, "denied", Fx.user, None, False))
    await asyncio.sleep(0.3)
    await t1.commit()
    r2 = await asyncio.wait_for(task, timeout=3)
    check("approve and deny at the same instant: the first one counts, the second does not",
          r1 is not None and r2 is None
          and await e.fetchval("SELECT status FROM approvals WHERE id=$1", a5) == "approved")
    await c1.close(); await c2.close()

    # approval step kind
    s4 = await new_step(e, run, "confirm", kind="approval", status="pending")
    a4 = uuid.uuid4()
    await q(e, "HoldStepForApproval", s4, None)
    await q(e, "InsertApproval", a4, s4, run, False, True, [], ["admin"], "Send the report?", {}, timedelta(hours=1), None, None)
    await q(e, "DecideApproval", a4, "approved", Fx.user, None, False)
    check("an approval step is never queued", await q(e, "ReleaseApprovedStep", s4) is None)
    rel = await q(e, "FinishWaitingStep", s4, "approval", "success", {"decision": "approved"}, None)
    check("an approval step succeeds when approved, with an output", rel is not None
          and await e.fetchval("SELECT status || ':' || (output->>'decision') FROM steps WHERE id=$1", s4) == "success:approved")
    check("approval with neither policy nor flow as its reason refused",
          await raises(e, Q["InsertApproval"][1], uuid.uuid4(), s4, run, False, False, [], ["admin"], "x", {},
                       timedelta(hours=1), None, None) in ("23514", "23505"))
    s6 = await new_step(e, run, "nameless", status="pending")
    a6 = uuid.uuid4()
    await q(e, "HoldStepForApproval", s6, inp)
    await q(e, "InsertApproval", a6, s6, run, False, True, [], ["admin"], "who?", {}, timedelta(hours=1), None, None)
    check("an approved row must name who decided",
          await raises(e, "UPDATE approvals SET status = 'approved', decided_at = now() WHERE id=$1", a6) == "23514")
    await q(e, "DecideApproval", a6, "denied", Fx.user, None, False)
    await q(e, "RejectStep", s6, "denied", "denied by admin")


async def t_remembered(e):
    print("Remembered approvals (D9)")
    await clear_queue(e)
    run = await new_run(e)
    triage, disk = "each/triage", "run_command"

    async def call(r, n, agent=triage, tool=disk, expires=timedelta(hours=1)):
        sid = await new_step(e, r, f"{agent}_{n}".replace("/", "_"), kind="tool_call", status="waiting", waiting_for="approval")
        aid = uuid.uuid4()
        row = await q(e, "InsertApproval", aid, sid, r, True, False, ["remote.exec"], ["admin"], "m", {}, expires, agent, tool)
        check(f"call {n} waits, and says until when", row["expires_at"] > datetime.now(timezone.utc))
        return sid, aid

    s1, a1 = await call(run, 1)
    s2, a2 = await call(run, 2)
    s3, a3 = await call(run, 3, tool="other_tool")
    s4, a4 = await call(run, 4, agent="verify/triage")
    asked = lambda r=run, agent=triage, tool=disk: q(e, "FindRememberedApproval", r, agent, tool)
    check("nothing is remembered before an answer", await asked() is None)
    await q(e, "DecideApproval", a1, "approved", Fx.user, "this once", False)
    check("this once: the next call asks again", await asked() is None)
    await q(e, "ReleaseApprovedStep", s1)
    s5, a5 = await call(run, 5)
    check("a denial cannot be remembered", await raises(e, Q["DecideApproval"][1], a5, "denied", Fx.user, None, True) == "23514")
    await q(e, "DecideApproval", a5, "approved", Fx.user, None, True)
    found = await asked()
    check("for good: the next call does not ask, and its approval is known", found is not None and found["id"] == a5)
    check("another tool, another agent and another run still ask", await asked(tool="other_tool") is None
          and await asked(agent="verify/triage") is None and await asked(r=await new_run(e)) is None)
    same = await q(e, "ListSameTool", run, triage, disk)
    check("the calls of that tool that already waited are found, and no others", [r["id"] for r in same] == [a2])
    check("an agent without a tool refused", await raises(
        e, Q["InsertApproval"][1], uuid.uuid4(), await new_step(e, run, "odd", status="pending"), run, True, False, [], ["admin"],
        "m", {}, timedelta(hours=1), triage, None) == "23514")


async def t_advance(e):
    print("Deciding what runs next: two steps of one scope finish at the same moment")
    await clear_queue(e)

    async def scope():
        run = await new_run(e)
        x = await new_step(e, run, "x")
        y = await new_step(e, run, "y")
        z = await new_step(e, run, "z", status="pending")        # needs x and y
        opt = await new_step(e, run, "opt", status="pending")    # needs x and y, "if" is false
        cx = await q(e, "ClaimStep", "wx", ["default"])
        cy = await q(e, "ClaimStep", "wy", ["default"])
        return run, x, y, z, opt, cx, cy

    async def decide(conn, run, z, opt):
        steps = {r["step_key"]: r["status"] for r in await q(conn, "ListStepsInScope", ROOT[run])}
        queued = None
        if steps["x"] == "success" and steps["y"] == "success":
            queued = await q(conn, "QueueStep", z, {"from": "advance"})
            await q(conn, "SkipStep", opt)
        return queued is not None

    # without the lock: the lost wake-up
    run, x, y, z, opt, cx, cy = await scope()
    a, b = await engine(), await engine()
    ta = a.transaction(); await ta.start()
    tb = b.transaction(); await tb.start()
    await q(a, "CompleteStep", cx["id"], "wx", cx["attempt"], {}, None, None, None)
    await q(b, "CompleteStep", cy["id"], "wy", cy["attempt"], {}, None, None, None)
    qa = await decide(a, run, z, opt)
    qb = await decide(b, run, z, opt)
    await ta.commit(); await tb.commit()
    stuck = await e.fetchval("SELECT status FROM steps WHERE id=$1", z)
    check("without LockScope the next step is never queued (this is the bug the lock prevents)",
          not qa and not qb and stuck == "pending", f"{qa} {qb} {stuck}")

    # with the lock
    await clear_queue(e)
    run, x, y, z, opt, cx, cy = await scope()
    ta = a.transaction(); await ta.start()
    tb = b.transaction(); await tb.start()
    await q(a, "CompleteStep", cx["id"], "wx", cx["attempt"], {}, None, None, None)
    await q(b, "CompleteStep", cy["id"], "wy", cy["attempt"], {}, None, None, None)
    await q(a, "LockScope", ROOT[run])
    qa = await decide(a, run, z, opt)

    async def second():
        await q(b, "LockScope", ROOT[run])
        return await decide(b, run, z, opt)

    task = asyncio.create_task(second())
    await asyncio.sleep(0.4)
    check("the second worker waits its turn", not task.done())
    # another scope of the same run must not be held up by the lock
    c = await engine()
    cont = await new_step(e, run, "each", kind="foreach", status="pending")
    t0 = time.monotonic()
    child = await asyncio.wait_for(new_scope(c, run, cont, "each[0]", {"item": "db1", "index": 0}), timeout=3)
    async with c.transaction():
        await asyncio.wait_for(q(c, "LockScope", child), timeout=3)
        await asyncio.wait_for(new_step(c, child, "df", path="each[0]/df"), timeout=3)
    check("meanwhile, another scope of the same run can be locked and worked on",
          time.monotonic() - t0 < 1.0)
    check("the container knows how many scopes it has opened",
          (await q(c, "CountScopesOpened", cont))["opened"] == 1)
    await c.close()
    await ta.commit()
    qb = await asyncio.wait_for(task, timeout=3)
    await tb.commit()
    st = {r["step_key"]: r["status"] for r in await q(e, "ListStepsInScope", ROOT[run])}
    check("with LockScope the second worker sees both results and queues the next step, once",
          not qa and qb and st["z"] == "queued", f"{qa} {qb} {st}")
    check("the step whose condition was false is skipped", st["opt"] == "skipped")
    check("queueing it a second time returns no row", await q(e, "QueueStep", z, {"again": True}) is None)
    await a.close(); await b.close()


async def t_fan_in(e):
    print("Fan-in: 40 children finishing at once")
    await clear_queue(e)
    run = await new_run(e)
    cont = await new_step(e, run, "each", kind="foreach", status="pending")
    await q(e, "StartContainer", cont, 40, {"items": 40})
    check("container waits for its children",
          await e.fetchval("SELECT status || ':' || waiting_for FROM steps WHERE id=$1", cont) == "waiting:children")
    conns = [await engine() for _ in range(8)]
    seen = []

    async def child(i):
        c = conns[i % len(conns)]
        async with locks[i % len(conns)]:
            r = await q(c, "ChildFinished", cont, i % 4 == 0)
            seen.append(r["done_children"])

    locks = [asyncio.Lock() for _ in conns]
    await asyncio.gather(*[child(i) for i in range(40)])
    row = await e.fetchrow("SELECT done_children, failed_children, expected_children FROM steps WHERE id=$1", cont)
    check("done counter is exactly 40", row["done_children"] == 40, str(dict(row)))
    check("failed counter is exactly 10", row["failed_children"] == 10)
    check("each caller saw a different count, so exactly one saw the last", sorted(seen) == list(range(1, 41)))
    fin = await q(e, "FinishWaitingStep", cont, "children", "success", {"results": []}, None)
    check("container completes", fin is not None)
    check("a child reporting after that is ignored", await q(e, "ChildFinished", cont, False) is None)
    for c in conns:
        await c.close()


async def t_timers(e):
    print("Timers")
    await clear_queue(e)
    run = await new_run(e)
    w = await new_step(e, run, "settle", kind="wait", status="pending")
    soon = await new_step(e, run, "soon", kind="wait", status="pending")
    now = await e.fetchval("SELECT now()")
    await q(e, "StartTimer", w, now + timedelta(minutes=10))
    await q(e, "StartTimer", soon, now - timedelta(seconds=1))
    async with e.transaction():
        due = await q(e, "DueTimers", 50)
        check("only the due timer is returned", [r["id"] for r in due] == [soon])
        other = await engine()
        async with other.transaction():
            check("a second clock sees it too, because this takes no lock", len(await q(other, "DueTimers", 50)) == 1)
        await q(e, "FinishWaitingStep", soon, "timer", "success", None, None)
    check("but only one of them can fire it",
          await q(other, "FinishWaitingStep", soon, "timer", "success", None, None) is None)
    await other.close()
    check("the wait step succeeded", await e.fetchval("SELECT status FROM steps WHERE id=$1", soon) == "success")
    check("the other is still waiting", await e.fetchval("SELECT status FROM steps WHERE id=$1", w) == "waiting")
    # loop: delay then next iteration
    lp = await new_step(e, run, "verify", kind="loop", status="pending")
    await q(e, "StartContainer", lp, None, None)
    await q(e, "StartTimer", lp, now + timedelta(hours=1))
    check("a loop cannot leave its delay early", await q(e, "StartContainer", lp, None, None) is None)
    await e.execute("UPDATE steps SET run_at = now() - interval '1 second' WHERE id = $1", lp)
    check("loop pauses on a timer between iterations",
          await e.fetchval("SELECT waiting_for FROM steps WHERE id=$1", lp) == "timer")
    await q(e, "StartContainer", lp, None, None)
    check("and goes back to waiting for the next iteration",
          await e.fetchval("SELECT waiting_for FROM steps WHERE id=$1", lp) == "children")


async def t_schedules(e):
    print("Schedules: two clocks, one start per slot")
    await e.execute("DELETE FROM trigger_state")
    slot = (await e.fetchval("SELECT date_trunc('minute', now())")) - timedelta(minutes=1)
    await q(e, "UpsertSchedule", Fx.wf, "nightly", True, slot)
    await q(e, "UpsertSchedule", Fx.wf, "paused", False, slot)
    await q(e, "UpsertSchedule", Fx.wf, "future", True, slot + timedelta(days=1))
    a, b = await engine(), await engine()
    ta = a.transaction(); await ta.start()
    la = await q(a, "TryClockLock")
    due_a = await q(a, "DueSchedules", 10)
    tb = b.transaction(); await tb.start()
    lb = await q(b, "TryClockLock")
    due_b = await asyncio.wait_for(q(b, "DueSchedules", 10), timeout=3)
    check("first clock gets the lock, second does not", la["locked"] and not lb["locked"])
    check("first clock sees the one due, enabled schedule", [r["trigger_id"] for r in due_a] == ["nightly"])
    check("a second clock sees it too, because this takes no lock", [r["trigger_id"] for r in due_b] == ["nightly"])
    await q(a, "LockWorkflow", Fx.wf)
    check("the first clock takes the schedule", (await q(a, "LockSchedule", Fx.wf, "nightly"))["next_fire_at"] == slot)

    async def second():
        await q(b, "LockWorkflow", Fx.wf)
        return await q(b, "LockSchedule", Fx.wf, "nightly")
    late = asyncio.create_task(second())
    await asyncio.sleep(0.3)
    key = f"sched:{Fx.wf}:nightly:{slot.isoformat()}"
    r1 = await new_run(a, dedupe=key, lane="timed", trigger="nightly", slot=slot)
    await q(a, "AdvanceSchedule", Fx.wf, "nightly", slot + timedelta(days=1), slot)
    waited = not late.done()
    await ta.commit()
    check("the second waits for the first, and then finds nothing due", waited and await late is None)
    await tb.commit()
    r2 = await new_run(b, dedupe=key, lane="timed", trigger="nightly", slot=slot)
    check("the slot starts one run", r1 is not None and r2 is None)
    fr = await q(e, "FindRun", key)
    check("and its key gives that run", fr["id"] == r1 and fr["status"] == "running")
    check("after advancing, nothing is due", len(await q(b, "DueSchedules", 10)) == 0)
    await q(e, "AdvanceSchedule", Fx.wf, "nightly", slot + timedelta(days=2), None)
    check("skipping slots leaves the last one that was run",
          await e.fetchval("SELECT last_fire_at FROM trigger_state WHERE trigger_id='nightly'") == slot)
    row = await e.fetchrow("SELECT scheduled_for, started_at, lane FROM runs WHERE id=$1", r1)
    check("the run records its slot and its actual start, in the timed lane",
          row["scheduled_for"] == slot and row["started_at"] is not None and row["lane"] == "timed")
    await e.execute("UPDATE workflows SET enabled = false WHERE id=$1", Fx.wf)
    await e.execute("UPDATE trigger_state SET next_fire_at = now() - interval '1 minute' WHERE trigger_id='nightly'")
    check("a disabled workflow's schedules do not fire", len(await q(b, "DueSchedules", 10)) == 0
          and await q(b, "LockSchedule", Fx.wf, "nightly") is None)
    await e.execute("UPDATE workflows SET enabled = true WHERE id=$1", Fx.wf)
    check("two webhooks cannot share a route",
          await raises(e, "INSERT INTO trigger_state (workflow_id, trigger_id, type, webhook_method, webhook_path) "
                          "VALUES ($1,'h1','webhook','POST','/hooks/disk'), ($1,'h2','webhook','POST','/hooks/disk')",
                       Fx.wf) == "23505")
    await a.close(); await b.close()


async def t_concurrency_slot(e):
    print("Concurrency limit of 1: two starts at the same instant")
    await e.execute("INSERT INTO workflows (id) VALUES ('single') ON CONFLICT DO NOTHING")
    a, b = await engine(), await engine()

    async def start(conn, hold):
        async with conn.transaction():
            await q(conn, "LockWorkflow", "single")
            n = (await q(conn, "CountRunningRuns", "single"))["running"]
            status = "running" if n < 1 else "queued"
            rid = await new_run(conn, status=status, wf="single")
            await asyncio.sleep(hold)
            return rid, status

    ra, rb = await asyncio.gather(start(a, 0.4), start(b, 0.4))
    statuses = sorted([ra[1], rb[1]])
    check("one runs, the other queues", statuses == ["queued", "running"], str(statuses))
    running = ra[0] if ra[1] == "running" else rb[0]
    queued = rb[0] if ra[1] == "running" else ra[0]
    await e.execute("UPDATE workflows SET current_version_id = $1 WHERE id = 'single'", (await q(
        e, "InsertWorkflowVersion", "single", {"concurrency": {"limit": 1}}, "sha-l", {}, Fx.user))["id"])
    n = await q(e, "CountRunningRuns", "single")
    check("a queued run is counted apart", (n["running"], n["queued"]) == (1, 1))
    check("no queue has room while the limit is reached", len(await q(e, "QueuesWithRoom", 10)) == 0)
    check("only a run that is over is returned to those that wait", len(await q(e, "FinishedRuns", [running, queued])) == 0)
    check("a queued run cannot succeed or fail", await q(e, "FinishRun", queued, "success", None, None) is None
          and await q(e, "FinishRun", queued, "failed", None, None) is None)
    await q(e, "FinishRun", running, "success", {"n": 1}, None)
    check("the end of a run makes room", [r["id"] for r in await q(e, "QueuesWithRoom", 10)] == ["single"])
    check("and its output can be read",
          [(r["id"], r["status"], r["output"]) for r in await q(e, "FinishedRuns", [running, queued])] == [(running, "success", {"n": 1})])
    async with a.transaction():
        await q(a, "LockWorkflow", "single")
        nxt = await q(a, "NextQueuedRun", "single")
        policy = (await q(a, "InsertPolicyVersion", 2, {"require_approval": {"remote.exec": "always"}}, Fx.user))["id"]
        started = await q(a, "StartQueuedRun", nxt["id"], policy)
    check("when the first finishes, the queued run starts", nxt["id"] == queued and started is not None
          and await e.fetchval("SELECT status FROM runs WHERE id=$1", queued) == "running")
    check("it follows the policy of now, and runs that had started keep theirs",
          (await q(e, "ReadRun", queued))["policy_version_id"] == policy
          and (await q(e, "LockRun", running))["policy_version_id"] == Fx.policy
          and (await q(e, "CurrentPolicy"))["id"] == policy
          and (await q(e, "GetPolicy", Fx.policy))["document"] == {})
    sk = await new_run(e, status="skipped", wf="single")
    check("a skipped run is recorded as finished",
          await e.fetchval("SELECT finished_at IS NOT NULL FROM runs WHERE id=$1", sk))
    fl = await new_run(e, status="failed", wf="single", error={"code": "concurrency_limit"})
    check("a run that the limit fails is finished, never started, and has its error", await e.fetchval(
        "SELECT finished_at IS NOT NULL AND started_at IS NULL AND error->>'code' = 'concurrency_limit' FROM runs WHERE id=$1", fl))
    waits = await new_run(e, status="queued", wf="single")
    async with e.transaction():
        await q(e, "LockRun", waits)
        await q(e, "RequestCancel", waits)
        ended = await q(e, "FinishRun", waits, "canceled", None, None)
    check("a queued run that is cancelled ends at once and never starts", ended is not None
          and await q(e, "StartQueuedRun", waits, Fx.policy) is None and await e.fetchval("SELECT started_at IS NULL FROM runs WHERE id=$1", waits))
    await a.close(); await b.close()


async def t_versions(e):
    print("Version numbers under concurrent saves")
    await e.execute("INSERT INTO workflows (id) VALUES ('versioned') ON CONFLICT DO NOTHING")
    conns = [await engine() for _ in range(5)]

    async def save(c, i):
        async with c.transaction():
            await q(c, "LockWorkflow", "versioned")
            row = await q(c, "InsertWorkflowVersion", "versioned", {"n": i}, f"sha-{i}", {}, Fx.user)
            await q(c, "SetCurrentVersion", "versioned", row["id"])
            return row["version"]

    vs = await asyncio.gather(*[save(c, i) for i, c in enumerate(conns)])
    check("five concurrent saves get versions 1 to 5", sorted(vs) == [1, 2, 3, 4, 5], str(vs))
    for c in conns:
        await c.close()


async def t_cancel(e):
    print("Cancelling a run")
    await clear_queue(e)
    run = await new_run(e)
    running = await new_step(e, run, "running_one")
    c = await q(e, "ClaimStep", "w", ["default"])
    queued = await new_step(e, run, "queued_one")
    pending = await new_step(e, run, "pending_one", status="pending")
    gated = await new_step(e, run, "gated_one", status="pending")
    ap = uuid.uuid4()
    await q(e, "HoldStepForApproval", gated, {})
    await q(e, "InsertApproval", ap, gated, run, True, False, [], ["admin"], "m", {}, timedelta(hours=1), None, None)
    hb = await q(e, "Heartbeat", running, "w", c["attempt"])
    check("heartbeat before the request: no cancel flag", hb is not None and hb["cancel_requested"] is False)
    async with e.transaction():
        rc = await q(e, "RequestCancel", run)
        gone = await q(e, "CancelOpenSteps", run)
        shut = await q(e, "CancelPendingApprovals", run)
        await q(e, "CancelOpenScopes", run)
    check("everything not yet started is cancelled at once",
          rc is not None and {r["id"] for r in gone} == {queued, pending, gated})
    check("the pending approval is closed and can no longer be approved",
          [(r["id"], r["step_id"]) for r in shut] == [(ap, gated)]
          and await e.fetchval("SELECT status FROM approvals WHERE id=$1", ap) == "canceled"
          and await q(e, "DecideApproval", ap, "approved", Fx.user, None, False) is None)
    hb = await q(e, "Heartbeat", running, "w", c["attempt"])
    check("the running step is told at its next heartbeat", hb is not None and hb["cancel_requested"] is True
          and (await q(e, "CountRunningSteps", run))["running"] == 1)
    cs = await q(e, "CancelStep", running, "w", c["attempt"])
    check("the worker reports it stopped", cs is not None
          and await e.fetchval("SELECT status FROM steps WHERE id=$1", running) == "canceled")
    check("nothing from the run can be claimed", await q(e, "ClaimStep", "w", ["default"]) is None)
    check("with no step left running, the run is finished as canceled",
          (await q(e, "CountRunningSteps", run))["running"] == 0
          and await q(e, "FinishRun", run, "canceled", None, None) is not None
          and await e.fetchval("SELECT status FROM scopes WHERE id=$1", ROOT[run]) == "canceled")
    check("a second cancel request returns no row", await q(e, "RequestCancel", run) is None)
    check("IsCancelRequested agrees", (await q(e, "IsCancelRequested", run))["cancel_requested"] is True)


async def t_notify(e):
    print("Workers are woken when a job is queued")
    await clear_queue(e)
    listener = await engine()
    got = []
    await listener.add_listener("step_queued", lambda conn, pid, chan, payload: got.append(payload))
    run = await new_run(e)
    await new_step(e, run, "n1", lane="timed")
    p = await new_step(e, run, "n2", status="pending")
    await asyncio.sleep(0.3)
    check("inserting a queued step notifies, with its lane", got == ["timed"], str(got))
    await q(e, "QueueStep", p, {})
    await asyncio.sleep(0.3)
    check("moving a step to queued notifies", got == ["timed", "default"], str(got))
    c = await q(e, "ClaimStep", "w", ["default"])
    await q(e, "Heartbeat", c["id"], "w", c["attempt"])
    await asyncio.sleep(0.3)
    check("claims and heartbeats do not notify", len(got) == 2, str(got))
    try:
        async with e.transaction():
            await new_step(e, run, "n3")
            raise RuntimeError("rollback")
    except RuntimeError:
        pass
    await asyncio.sleep(0.3)
    check("a rolled-back insert does not notify", len(got) == 2, str(got))
    await listener.close()


async def t_overdue(e):
    print("Time limits")
    await clear_queue(e)
    run = await new_run(e)
    s = await new_step(e, run, "slow", timeout=timedelta(seconds=30))
    c = await q(e, "ClaimStep", "w", ["default"])
    db_now = await e.fetchval("SELECT now()")
    check("claim sets the deadline from the step's time limit",
          c["timeout_at"] is not None and abs((c["timeout_at"] - db_now).total_seconds() - 30) < 2)
    cont = await new_step(e, run, "big_loop", kind="loop", status="pending", timeout=timedelta(minutes=5))
    await q(e, "StartContainer", cont, None, None)
    check("nothing overdue yet", len(await q(e, "ExpireOverdueSteps", timedelta(seconds=10))) == 0)
    await e.execute("UPDATE steps SET timeout_at = now() - interval '1 minute' WHERE id = ANY($1::uuid[])", [s, cont])
    ex = await q(e, "ExpireOverdueSteps", timedelta(seconds=10))
    check("an overdue container is left to OverdueContainers", {r["id"] for r in ex} == {s})
    for r in await q(e, "OverdueContainers", 50):
        ex.append(r)
        await q(e, "FinishWaitingStep", r["id"], r["waiting_for"], "failed", None, {"code": "timeout"})
    check("overdue attempt and overdue container both fail with code timeout",
          {r["id"] for r in ex} == {s, cont}
          and await e.fetchval("SELECT count(*) FROM steps WHERE id = ANY($1::uuid[]) AND status='failed' "
                               "AND error->>'code' = 'timeout' AND waiting_for IS NULL", [s, cont]) == 2)
    check("the worker's late success is rejected",
          await q(e, "CompleteStep", s, "w", c["attempt"], {}, None, None, None) is None)
    nolimit = await new_step(e, run, "nolimit")
    c2 = await q(e, "ClaimStep", "w", ["default"])
    check("a step without a time limit gets no deadline", c2["id"] == nolimit and c2["timeout_at"] is None)


async def t_agent_usage(e):
    print("Agent budget accounting")
    await clear_queue(e)
    run = await new_run(e)
    agent = await new_step(e, run, "triage", kind="agent", status="pending")
    await q(e, "StartContainer", agent, 1, None)
    child = await new_scope(e, run, agent, "triage")
    for n, (tin, tout, cost) in enumerate([(1200, 300, "0.004500"), (1800, 150, "0.005100")], start=1):
        await new_step(e, child, f"turn_{n}", path=f"triage/turn_{n}", kind="model_turn", rerun_safe=True)
        c = await q(e, "ClaimStep", "w", ["default"])
        await q(e, "CompleteStep", c["id"], "w", c["attempt"], {"role": "assistant"}, tin, tout, Decimal(cost))
        await new_step(e, child, f"call_{n}_1", path=f"triage/call_{n}_1", kind="tool_call")
        c = await q(e, "ClaimStep", "w", ["default"])
        await q(e, "CompleteStep", c["id"], "w", c["attempt"], {"stdout": ""}, None, None, None)
    u = await q(e, "AgentUsage", child)
    check("turns, tool calls, tokens and cost add up",
          u["turns"] == 2 and u["tool_calls"] == 2 and u["tokens"] == 3450 and u["cost_usd"] == Decimal("0.009600"),
          str(dict(u)))
    order = [r["step_key"] for r in await q(e, "ListStepsInScope", child)]
    check("the conversation reads back in order", order == ["turn_1", "call_1_1", "turn_2", "call_2_1"], str(order))
    check("paths are unique across the whole run",
          await raises(e, Q["InsertStep"][1], uuid.uuid4(), ROOT[run], run, "dup", "triage/turn_1", "node", "x.y", None,
                       "pending", None, False, 1, None, "default", 50, None) == "23505")


async def t_notifications(e):
    print("Outbox for pings")
    await e.execute("DELETE FROM notifications")
    for i in range(6):
        await q(e, "InsertNotification", "worker_lost", {"n": i}, None, None)
    a, b = await engine(), await engine()
    ta = a.transaction(); await ta.start()
    got_a = await q(a, "ClaimNotifications", 4, timedelta(minutes=1))
    got_b = await asyncio.wait_for(q(b, "ClaimNotifications", 4, timedelta(minutes=1)), timeout=3)
    await ta.commit()
    ids_a, ids_b = {r["id"] for r in got_a}, {r["id"] for r in got_b}
    check("two senders take different rows", len(ids_a) == 4 and len(ids_b) == 2 and not (ids_a & ids_b))
    check("claimed rows are not handed out again while leased",
          len(await q(e, "ClaimNotifications", 10, timedelta(minutes=1))) == 0)
    first = sorted(ids_a)[0]
    sent = await q(e, "MarkNotificationSent", first, 1)
    check("a sent ping gives its row", sent is not None)

    async def report_changes_nothing(id, attempt):
        before = await e.fetchrow("SELECT * FROM notifications WHERE id=$1", id)
        rows = [await q(e, "MarkNotificationSent", id, attempt),
                await q(e, "MarkNotificationFailed", id, "late", timedelta(0), 1, attempt)]
        return rows == [None, None] and await e.fetchrow("SELECT * FROM notifications WHERE id=$1", id) == before

    check("a second report on a sent ping changes nothing", await report_changes_nothing(first, 1))
    second = sorted(ids_a)[1]
    failed = await q(e, "MarkNotificationFailed", second, "discord 503", timedelta(0), 3, 1)
    check("a failed attempt that is not the last leaves it pending", failed["status"] == "pending")
    again = await q(e, "ClaimNotifications", 10, timedelta(minutes=1))
    check("a failed send comes back for another try; a sent one does not",
          [r["id"] for r in again] == [second] and again[0]["attempts"] == 2)
    check("a late report from the attempt before changes nothing", await report_changes_nothing(second, 1))
    await q(e, "MarkNotificationFailed", second, "discord 503", timedelta(0), 3, 2)
    await q(e, "ClaimNotifications", 10, timedelta(minutes=1))
    last = await q(e, "MarkNotificationFailed", second, "discord 503", timedelta(0), 3, 3)
    check("a second report on a ping that was given up changes nothing", await report_changes_nothing(second, 3))
    check("after the last attempt it is marked failed and left alone",
          last["status"] == "failed" and await e.fetchval("SELECT status FROM notifications WHERE id=$1", second) == "failed"
          and len(await q(e, "ClaimNotifications", 10, timedelta(0))) == 0)
    await e.execute("UPDATE notifications SET next_attempt_at = now() - interval '1 second' WHERE status='pending'")
    check("a lease that runs out makes the row due again (sender died mid-send)",
          len(await q(e, "ClaimNotifications", 10, timedelta(minutes=1))) == 4)
    await a.close(); await b.close()


async def t_workers(e):
    print("Worker registry")
    await q(e, "RegisterWorker", "box-1:4242", "box", 4242, "0.1.0", ["default", "timed"])
    await q(e, "RegisterWorker", "box-1:4242", "box", 4243, "0.1.1", ["timed"])
    await q(e, "WorkerSeen", "box-1:4242")
    row = await e.fetchrow("SELECT pid, engine_version, lanes, stopped_at FROM workers WHERE id='box-1:4242'")
    check("registering again updates the row", row["pid"] == 4243 and row["lanes"] == ["timed"])
    await q(e, "WorkerStopped", "box-1:4242")
    check("a clean stop is recorded", await e.fetchval("SELECT stopped_at IS NOT NULL FROM workers WHERE id='box-1:4242'"))


async def t_retention(e):
    print("Pruning old runs keeps the history")
    await clear_queue(e)
    run = await new_run(e)
    cont = await new_step(e, run, "each", kind="foreach", status="pending")
    await q(e, "StartContainer", cont, 1, None)
    child = await new_scope(e, run, cont, "each[0]", {"item": "db1", "index": 0})
    cs = await new_step(e, child, "df", path="each[0]/df", status="pending")
    ap = uuid.uuid4()
    await q(e, "HoldStepForApproval", cs, {})
    await q(e, "InsertApproval", ap, cs, run, True, False, [], ["admin"], "m", {}, timedelta(hours=1), None, None)
    await q(e, "InsertNotification", "approval_requested", {}, ap, run)
    await e.execute("INSERT INTO step_logs (step_id, attempt, stream, line) VALUES ($1, 1, 'stdout', 'hello')", cs)
    await q(e, "AppendEvent", "run.created", run, run, None, "user", str(Fx.user), {})
    await q(e, "AppendEvent", "approval.requested", run, child, cs, "engine", None, {})
    await q(e, "DecideApproval", ap, "denied", Fx.user, None, False)
    await q(e, "RejectStep", cs, "denied", "denied by admin")
    fs = await q(e, "FinishScope", child, "failed", None, {"code": "denied"})
    cf = await q(e, "ChildFinished", cont, True)
    fw = await q(e, "FinishWaitingStep", cont, "children", "failed", None, {"code": "child_failed"})
    ft = await q(e, "FinishScope", ROOT[run], "failed", None, {"code": "step_failed"})
    fr = await q(e, "FinishRun", run, "failed", None, {"code": "step_failed"})
    check("a failure travels up: scope, the step that opened it, the top scope, the run",
          fs["parent_step_id"] == cont and cf["done_children"] == 1 and cf["failed_children"] == 1
          and fw["scope_id"] == ROOT[run] and ft["parent_step_id"] is None and ft["run_id"] == run
          and fr["workflow_id"] == Fx.wf)
    check("finishing a scope twice returns no row", await q(e, "FinishScope", child, "success", None, None) is None)
    keep = await new_run(e)
    await q(e, "FinishRun", keep, "success", None, None)
    check("a recent run is not pruned", len(await q(e, "PruneRuns", timedelta(days=30), 100)) == 0)
    await e.execute("UPDATE runs SET finished_at = now() - interval '90 days' WHERE id=$1", run)
    check("the engine role has no DELETE on steps or approvals",
          await raises(e, "DELETE FROM steps WHERE id=$1", cs) == "42501"
          and await raises(e, "DELETE FROM approvals WHERE id=$1", ap) == "42501")
    pr = await q(e, "PruneRuns", timedelta(days=30), 100)
    check("the old run is pruned", [r["id"] for r in pr] == [run])
    left = await e.fetchrow(
        "SELECT (SELECT count(*) FROM runs WHERE id=$1) AS runs,"
        " (SELECT count(*) FROM scopes WHERE run_id=$1) AS scopes,"
        " (SELECT count(*) FROM steps WHERE run_id=$1) AS steps,"
        " (SELECT count(*) FROM approvals WHERE run_id=$1) AS approvals,"
        " (SELECT count(*) FROM step_logs WHERE step_id=$2) AS logs", run, cs)
    check("its scopes, steps, approvals and logs went with it", tuple(left) == (0, 0, 0, 0, 0), str(dict(left)))
    hist = await q(e, "RunHistory", run)
    check("its events are all still in the log", [r["type"] for r in hist] == ["run.created", "approval.requested"])
    check("the sent ping survives, detached from the approval",
          await e.fetchval("SELECT count(*) FROM notifications WHERE run_id=$1 AND approval_id IS NULL", run) == 1)
    check("the other run is untouched", await e.fetchval("SELECT count(*) FROM runs WHERE id=$1", keep) == 1)
    check("a workflow with runs or versions cannot be deleted by the engine role",
          await raises(e, "DELETE FROM workflows WHERE id=$1", Fx.wf) == "42501")


async def t_scale(e, o):
    print("Queue speed with a large history behind it")
    await clear_queue(e)
    run = await new_run(e)
    t0 = time.monotonic()
    await o.execute(
        "INSERT INTO steps (id, scope_id, run_id, step_key, path, kind, node, status, worker_id, attempt,"
        " started_at, finished_at, output) "
        "SELECT gen_random_uuid(), $1, $2, 'h' || g, 'h' || g, 'node', 'ssh.exec', 'success', 'w', 1, now(), now(),"
        " '{\"stdout\": \"ok\"}' FROM generate_series(1, 300000) g", ROOT[run], run)
    load = time.monotonic() - t0
    for i in range(400):
        await new_step(e, run, f"q{i}", priority=10 + (i % 5) * 20)
    await o.execute("ANALYZE steps")
    kind, sql = Q["ClaimStep"]
    plan = await e.fetchval("EXPLAIN (FORMAT JSON) " + sql, "w", ["default"])
    plan_text = plan if isinstance(plan, str) else json.dumps(plan)
    nodes = sorted(set(re.findall(r'"Node Type": "([^"]+)"', plan_text)))
    idx = sorted(set(re.findall(r'"Index Name": "([^"]+)"', plan_text)))
    print(f"       claim plan nodes: {nodes}; indexes: {idx}")
    check("300,000 finished steps loaded as history",
          await e.fetchval("SELECT count(*) FROM steps WHERE run_id=$1 AND status='success'", run) == 300000, f"{load:.1f}s")
    check("the claim uses the small queue index, not a scan of the table",
          "steps_queue" in plan_text and "Seq Scan" not in plan_text, plan_text[:400])
    sizes = await o.fetchrow("SELECT pg_relation_size('steps_queue') AS q, pg_relation_size('steps') AS t")
    t0 = time.monotonic()
    n = 0
    while True:
        c = await q(e, "ClaimStep", "w", ["default"])
        if c is None:
            break
        n += 1
    per = (time.monotonic() - t0) / n * 1000
    check(f"400 claims, {per:.2f} ms each from one connection (queue index {sizes['q'] // 1024} kB, "
          f"table {sizes['t'] // (1024 * 1024)} MB)", n == 400 and per < 20, f"{n} claims {per:.2f}ms")
    await e.execute("UPDATE steps SET last_ping = now() - interval '5 minutes' WHERE status='running' AND run_id=$1", run)
    rp = await e.fetchval("EXPLAIN (FORMAT JSON) " + Q["ReapLostSteps"][1], timedelta(seconds=30), 3)
    rp_text = rp if isinstance(rp, str) else json.dumps(rp)
    idx = sorted(set(re.findall(r'"Index Name": "([^"]+)"', rp_text)))
    print(f"       reaper plan indexes: {idx}")
    check("the reaper uses its own small index", "steps_running" in rp_text and "Seq Scan" not in rp_text, rp_text[:300])
    return per, sizes


async def main():
    setup_database()
    print(f"Migration applied as wf_owner to a fresh database. {len(Q)} named statements loaded.\n")
    e, o = await engine(), await owner()
    ver = await e.fetchval("SHOW server_version")
    await fixtures(e)
    await t_prepare_all(e)
    await t_append_only(e, o)
    await t_event_partitions(e, o)
    await t_dedupe(e)
    await t_claim_concurrent(e)
    await t_claim_stress(e)
    await t_claim_order(e)
    await t_fencing(e)
    await t_reaper(e)
    await t_retry(e)
    await t_constraints(e)
    await t_no_reopen_and_frozen_input(e)
    await t_approvals(e)
    await t_remembered(e)
    await t_advance(e)
    await t_fan_in(e)
    await t_timers(e)
    await t_schedules(e)
    await t_concurrency_slot(e)
    await t_versions(e)
    await t_cancel(e)
    await t_notify(e)
    await t_overdue(e)
    await t_agent_usage(e)
    await t_notifications(e)
    await t_workers(e)
    await t_retention(e)
    await t_scale(e, o)
    used = set()
    src = open(__file__).read()
    for name in Q:
        if re.search(rf'"{name}"', src):
            used.add(name)
    unused = sorted(set(Q) - used)
    await e.close(); await o.close()
    passed = sum(1 for _, ok, _ in results if ok)
    failed = [(n, d) for n, ok, d in results if not ok]
    print(f"\nPostgreSQL {ver}")
    print(f"{passed} checks passed, {len(failed)} failed")
    print(f"statements run by a scenario: {len(used)} of {len(Q)}" + (f" (prepared only: {', '.join(unused)})" if unused else ""))
    for n, d in failed:
        print(f"FAILED: {n}  {d}")
    sys.exit(1 if failed else 0)


asyncio.run(main())
