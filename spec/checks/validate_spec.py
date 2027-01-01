"""Checks the draft schemas: they are valid 2020-12, the examples pass,
broken documents fail, and the examples agree with the node manifests."""
import copy
import json
import re
import sys
from pathlib import Path

from jsonschema import Draft202012Validator

SPEC = Path(sys.argv[1])
load = lambda p: json.loads((SPEC / p).read_text())

wf_schema = load("schema/workflow.schema.json")
mf_schema = load("schema/node-manifest.schema.json")
cf_schema = load("schema/engine-config.schema.json")
Draft202012Validator.check_schema(wf_schema)
Draft202012Validator.check_schema(mf_schema)
Draft202012Validator.check_schema(cf_schema)
WF = Draft202012Validator(wf_schema)
MF = Draft202012Validator(mf_schema)
CF = Draft202012Validator(cf_schema)
print("schemas: all three valid draft 2020-12")

fails = 0


def errors(v, doc):
    return sorted(v.iter_errors(doc), key=lambda e: list(e.absolute_path))


def expect_valid(v, doc, label):
    global fails
    errs = errors(v, doc)
    if errs:
        fails += 1
        print(f"FAIL (should pass) {label}")
        for e in errs[:6]:
            print("   ", "/".join(map(str, e.absolute_path)) or "<root>", "->", e.message[:160])
    else:
        print(f"ok   valid    {label}")


def expect_invalid(v, doc, label):
    global fails
    if errors(v, doc):
        print(f"ok   rejected {label}")
    else:
        fails += 1
        print(f"FAIL (should be rejected) {label}")


full = load("examples/disk-cleanup.workflow.json")
minimal = load("examples/minimal.workflow.json")
ssh = load("examples/ssh.manifest.json")
discord = load("examples/discord.manifest.json")
config = load("examples/engine-config.json")

expect_valid(WF, minimal, "minimal.workflow.json")
expect_valid(WF, full, "disk-cleanup.workflow.json")
expect_valid(MF, ssh, "ssh.manifest.json")
expect_valid(MF, discord, "discord.manifest.json")
expect_valid(CF, config, "engine-config.json")


def mutated(base, fn):
    d = copy.deepcopy(base)
    fn(d)
    return d


def step(d, sid):
    return next(s for s in d["steps"] if s["id"] == sid)


neg_wf = {
    "unknown top-level key": lambda d: d.update(stepz=[]),
    "catch_up of zero (say none instead)": lambda d: d["triggers"][0].update(catch_up=0),
    "catch_up negative": lambda d: d["triggers"][0].update(catch_up=-1),
    "catch_up as a fraction": lambda d: d["triggers"][0].update(catch_up=2.5),
    "catch_up with an unknown word": lambda d: d["triggers"][0].update(catch_up="all"),
    "catch_up as a number in quotes": lambda d: d["triggers"][0].update(catch_up="10"),
    "the old on_missed key": lambda d: d["triggers"][0].update(on_missed="last"),
    "catch_up on a webhook trigger": lambda d: d["triggers"][1].update(catch_up=5),
    "missing schema_version": lambda d: d.pop("schema_version"),
    "wrong schema_version": lambda d: d.update(schema_version="v2"),
    "empty steps": lambda d: d.update(steps=[]),
    "unknown step type": lambda d: step(d, "settle").update(type="parallel"),
    "misspelled step field": lambda d: step(d, "check_hosts").update(concurency=3),
    "step id with capitals and dash": lambda d: step(d, "settle").update(id="Bad-Id"),
    "node step without node": lambda d: step(d, "report").pop("node"),
    "node ref without module": lambda d: step(d, "report").update(node="send_message"),
    "loop without max_iterations": lambda d: step(d, "verify").pop("max_iterations"),
    "loop until not an expression": lambda d: step(d, "verify").update(until="exit_code == 0"),
    "foreach without steps": lambda d: step(d, "check_hosts").pop("steps"),
    "nested step broken": lambda d: step(d, "check_hosts")["steps"][0].update(typo=True),
    "agent without budget": lambda d: step(d, "triage").pop("budget"),
    "agent budget without max_turns": lambda d: step(d, "triage")["budget"].pop("max_turns"),
    "agent tool with unknown field": lambda d: step(d, "triage")["tools"][0].update(sudo=True),
    "retry on an approval": lambda d: step(d, "confirm_report").update(retry={"max_attempts": 2}),
    "retry on an agent": lambda d: step(d, "triage").update(retry={"max_attempts": 2}),
    "require_approval on a wait": lambda d: step(d, "settle").update(require_approval=True),
    "approval without message": lambda d: step(d, "confirm_report").pop("message"),
    "approval with empty approvers": lambda d: step(d, "confirm_report").update(approvers=[]),
    "wait with both for and until": lambda d: step(d, "settle").update(until="2027-01-01T00:00:00Z"),
    "wait with neither": lambda d: step(d, "settle").pop("for"),
    "wait with a timeout": lambda d: step(d, "settle").update(timeout="1h"),
    "bad duration": lambda d: step(d, "confirm_report").update(timeout="12 hours"),
    "on_error unknown value": lambda d: step(d, "report").update(on_error="ignore"),
    "webhook trigger without auth": lambda d: d["triggers"][1].pop("auth"),
    "webhook hmac without credential": lambda d: d["triggers"][1]["auth"].pop("credential"),
    "webhook credential name with a space": lambda d: d["triggers"][1]["auth"].update(credential="alert hook"),
    "credential name with capitals": lambda d: step(d, "report")["credentials"].update(webhook="Ops"),
    "credential name of 64 characters": lambda d: step(d, "report")["credentials"].update(webhook="a" * 64),
    "schedule with 4 cron fields": lambda d: d["triggers"][0].update(cron="0 2 * *"),
    "schedule with webhook field": lambda d: d["triggers"][0].update(path="/x"),
    "input schema not an object schema": lambda d: d.update(input={"type": "string"}),
    "priority out of range": lambda d: d.update(priority=500),
    "concurrency without limit": lambda d: d.update(concurrency={"on_limit": "skip"}),
    "switch without cases": lambda d: step(d, "escalate").pop("cases"),
    "switch with empty cases": lambda d: step(d, "escalate").update(cases=[]),
    "switch case without when": lambda d: step(d, "escalate")["cases"][0].pop("when"),
    "switch case without id": lambda d: step(d, "escalate")["cases"][0].pop("id"),
    "switch case named default": lambda d: step(d, "escalate")["cases"][0].update(id="default"),
    "switch case when not an expression": lambda d: step(d, "escalate")["cases"][0].update(when="true"),
    "switch case with unknown field": lambda d: step(d, "escalate")["cases"][0].update(otherwise=[]),
    "switch with retry": lambda d: step(d, "escalate").update(retry={"max_attempts": 2}),
    "switch default empty": lambda d: step(d, "escalate").update(default=[]),
    "cases on a node step": lambda d: step(d, "report").update(cases=[]),
    "tool marker with extra key": lambda d: step(d, "triage")["tools"][0]["with"]["host"].update(default="x"),
    "tool marker false": lambda d: step(d, "triage")["tools"][0]["with"].update(command={"$from_agent": False}),
    "tool marker empty text": lambda d: step(d, "triage")["tools"][0]["with"].update(command={"$from_agent": ""}),
    "tool marker a number": lambda d: step(d, "triage")["tools"][0]["with"].update(command={"$from_agent": 1}),
    "$from_agent in a node step": lambda d: step(d, "report")["with"].update(content={"$from_agent": True}),
}
for label, fn in neg_wf.items():
    expect_invalid(WF, mutated(full, fn), "workflow: " + label)

neg_cf = {
    "unknown top-level key": lambda d: d.update(providers={}),
    "missing config_version": lambda d: d.pop("config_version"),
    "a capability that does not exist": lambda d: d["policy"]["require_approval"].update({"remote.exce": "always"}),
    "a rule that does not exist": lambda d: d["policy"]["require_approval"].update({"remote.exec": "never"}),
    "a rule as true": lambda d: d["policy"]["require_approval"].update({"remote.exec": True}),
    "approval_timeout of zero": lambda d: d["policy"].update(approval_timeout="0h"),
    "notifier without credential": lambda d: d["notifier"].pop("credential"),
    "a webhook URL instead of a credential name": lambda d: d["notifier"].update(credential="https://discord.example/api/webhooks/1/x"),
    "web_url with a password": lambda d: d["notifier"].update(web_url="https://user:word@patchbay.example.com"),
    "web_url that is not a web address": lambda d: d["notifier"].update(web_url="javascript:alert(1)"),
    "catch_up of zero (say none instead)": lambda d: d["defaults"].update(catch_up=0),
    "restarts below zero": lambda d: d["defaults"].update(restarts=-1),
    "restarts as a word": lambda d: d["defaults"].update(restarts="unlimited"),
}
for label, fn in neg_cf.items():
    expect_invalid(CF, mutated(config, fn), "config: " + label)

pos_cf = {
    "nothing but the version": lambda d: [d.pop(k) for k in list(d) if k != "config_version"],
    "a policy without rules": lambda d: d.update(policy={}),
    "no restarts": lambda d: d["defaults"].update(restarts=0),
    "catch_up unlimited": lambda d: d["defaults"].update(catch_up="unlimited"),
    "web_url with a path": lambda d: d["notifier"].update(web_url="http://ops.internal:8080/patchbay"),
}
for label, fn in pos_cf.items():
    expect_valid(CF, mutated(config, fn), "config: " + label)
labels = [c["const"] for c in mf_schema["$defs"]["capability"]["oneOf"]]
if labels == list(cf_schema["$defs"]["policy"]["properties"]["require_approval"]["properties"]):
    print("ok   the policy knows the same capabilities as the manifests")
else:
    fails += 1
    print("FAIL the policy knows other capabilities than the manifests")

# things that must stay legal
pos_wf = {
    "credential name of 63 characters": lambda d: step(d, "report")["credentials"].update(webhook="a" * 63),
    "webhook with auth none": lambda d: d["triggers"][1].update(auth={"type": "none"}),
    "wait until timestamp": lambda d: (step(d, "settle").pop("for"), step(d, "settle").update(until="2027-01-01T00:00:00Z")),
    "foreach over literal array": lambda d: step(d, "check_hosts").update(items=["a", "b"]),
    "needs empty list": lambda d: step(d, "settle").update(needs=[]),
    "per-step ui block": lambda d: step(d, "report").update(ui={"x": 1, "note": "anything"}),
    "agent with no tools": lambda d: step(d, "triage").pop("tools"),
    "loop without until": lambda d: step(d, "verify").pop("until"),
    "switch without default": lambda d: step(d, "escalate").pop("default"),
    "tool with every param fixed": lambda d: step(d, "triage")["tools"][0].update(
        **{"with": {"user": "ops", "host": "app-1.internal", "command": "uptime"}}),
    "tool param fixed to an object": lambda d: step(d, "triage")["tools"][0]["with"].update(port={"note": "plain object"}),
    "schedule without catch_up": lambda d: d["triggers"][0].pop("catch_up"),
    "catch_up as a larger number": lambda d: d["triggers"][0].update(catch_up=250),
    "catch_up none": lambda d: d["triggers"][0].update(catch_up="none"),
    "catch_up unlimited": lambda d: d["triggers"][0].update(catch_up="unlimited"),
}
for label, fn in pos_wf.items():
    expect_valid(WF, mutated(full, fn), "workflow variant: " + label)

neg_mf = {
    "unknown capability": lambda d: d["nodes"][0].update(capabilities=["net.outbound", "root.everything"]),
    "missing idempotency": lambda d: d["nodes"][0].pop("idempotency"),
    "missing capabilities": lambda d: d["nodes"][0].pop("capabilities"),
    "params not an object schema": lambda d: d["nodes"][0].update(params={"type": "string"}),
    "bad version": lambda d: d.update(version="1.0"),
    "module with dot": lambda d: d.update(module="aws.s3"),
    "no nodes": lambda d: d.update(nodes=[]),
    "unknown node field": lambda d: d["nodes"][0].update(sandbox=False),
    "credential type without schema": lambda d: d["credential_types"]["key"].pop("schema"),
}
for label, fn in neg_mf.items():
    expect_invalid(MF, mutated(ssh, fn), "manifest: " + label)
expect_valid(MF, mutated(ssh, lambda d: d["nodes"][0].update(capabilities=[], idempotency="safe")),
             "manifest variant: no capabilities")

# ---- second stage, as the engine would do it: examples against manifests ----
nodes = {}
for m in (ssh, discord):
    for n in m["nodes"]:
        nodes[f'{m["module"]}.{n["name"]}'] = (m, n)
WHOLE_EXPR = re.compile(r"^\$\{[\s\S]+\}$")


def check_with(node_ref, with_, creds, where, pinned_only=False):
    global fails
    if node_ref not in nodes:
        fails += 1
        print(f"FAIL {where}: unknown node {node_ref}")
        return
    m, n = nodes[node_ref]
    params = copy.deepcopy(n["params"])
    handed = {k for k, v in with_.items() if isinstance(v, dict) and "$from_agent" in v}
    if handed and not pinned_only:
        fails += 1
        print(f"FAIL {where}: $from_agent used outside a tool grant")
    literal = {k: v for k, v in with_.items()
               if k not in handed and not (isinstance(v, str) and "${" in v)}
    unknown = set(with_) - set(params.get("properties", {}))
    # expression-valued and model-supplied params are checked again after they resolve;
    # every required param must still be fixed, computed or handed over
    params["required"] = [r for r in params.get("required", []) if r in literal]
    missing = [r for r in n["params"].get("required", []) if r not in with_]
    if missing:
        fails += 1
        print(f"FAIL {where}: required params neither fixed nor handed over: {missing}")
    if pinned_only:
        where += f" (model sets: {sorted(handed) or 'nothing'})"
    errs = list(Draft202012Validator(params).iter_errors(literal))
    slots = set(n.get("credentials", {}))
    if unknown or errs or set(creds) != slots:
        fails += 1
        print(f"FAIL {where}: unknown={unknown} errors={[e.message for e in errs]} creds={set(creds)} slots={slots}")
    else:
        print(f"ok   matches manifest  {where} -> {node_ref}")


def walk(steps, path=""):
    global fails
    for s in steps:
        p = f"{path}/{s['id']}".lstrip("/")
        if s["type"] == "node":
            check_with(s["node"], s.get("with", {}), s.get("credentials", {}), p)
            idem = nodes.get(s["node"], (None, {}))[1].get("idempotency")
            if "retry" in s and idem == "unsafe":
                fails += 1
                print(f"FAIL {p}: retry on {s['node']}, which is marked unsafe")
        if s["type"] == "agent":
            for t in s.get("tools", []):
                m, n = nodes.get(t["node"], (None, {}))
                if not n.get("agent_tool"):
                    fails += 1
                    print(f"FAIL {p}: {t['node']} is not marked agent_tool")
                check_with(t["node"], t.get("with", {}), t.get("credentials", {}), p + " tool", pinned_only=True)
        if "steps" in s:
            walk(s["steps"], p)
        if s["type"] == "switch":
            for c in s["cases"]:
                walk(c["steps"], f"{p}/{c['id']}")
            walk(s.get("default", []), f"{p}/default")


for name, doc in (("minimal", minimal), ("disk-cleanup", full)):
    walk(doc["steps"], name + ":")
    walk(doc.get("on_failure", []), name + ":on_failure")

# the unsafe-runs-once rule must catch a retry put back on an ssh.exec step
before = fails
probe = mutated(full, lambda d: step(d, "check_hosts")["steps"][0].update(retry={"max_attempts": 3}))
expect_valid(WF, probe, "retry on an unsafe node still passes the JSON Schema (the schema cannot see manifests)")
walk(probe["steps"], "probe:")
caught = fails - before
fails = before
if caught == 1:
    print("ok   second stage rejects retry on an unsafe node")
else:
    fails += 1
    print(f"FAIL second stage did not reject retry on an unsafe node (caught {caught})")
safe_ssh = copy.deepcopy(nodes["ssh.exec"]); safe_ssh[1]["idempotency"] = "keyed"
saved, nodes["ssh.exec"] = nodes["ssh.exec"], safe_ssh
before = fails
walk(probe["steps"], "probe-keyed:")
if fails != before:
    print("FAIL retry on a keyed node should be accepted")
else:
    print("ok   second stage accepts retry once the node is marked keyed")
nodes["ssh.exec"] = saved

print("\nRESULT:", "all checks passed" if not fails else f"{fails} check(s) failed")
sys.exit(1 if fails else 0)
