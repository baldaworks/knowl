#!/usr/bin/env python3
"""Evaluate a workspace policy with real Knowl generation and Callee editorial review."""
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys

import yaml




def write_json(path, value):
    path.write_text(json.dumps(value, ensure_ascii=False, indent=2) + "\n")


def run(args, cwd, log):
    env = {k: v for k, v in os.environ.items() if not k.startswith("KNOWL_")}
    with log.open("w") as stderr:
        return subprocess.run(args, cwd=cwd, stderr=stderr, stdout=subprocess.PIPE,
                              text=True, check=True, timeout=900, env=env).stdout


def read_case(path):
    data = json.loads(path.read_text())
    checks = data["checks"]
    if not isinstance(checks, list) or not checks or not all(isinstance(c, str) and c.strip() for c in checks):
        raise ValueError(f"{path}: checks must be a nonempty list of criteria")
    case = {"checks": checks, "source": (path.parent / data["source"]).read_text()}
    if "current" in data:
        page = Path(data["page"])
        if page.is_absolute() or ".." in page.parts or page.suffix != ".md" or page.name in ("index.md", "log.md"):
            raise ValueError(f"{path}: invalid wiki-relative page path")
        case.update(page=page, current=(path.parent / data["current"]).read_text())
    return case


def fixture_page(current, source):
    # Match the filesystem adapter's SHA-256 revision for the staged bytes.
    first, separator, rest = current.partition("\n")
    header, end, body = rest.partition("\n---\n")
    if first != "---" or not separator or not end:
        raise ValueError("current must be an OKF page with YAML frontmatter")
    meta = yaml.safe_load(header)
    refs = meta["knowl"]["source_refs"]
    if not isinstance(refs, list) or len(refs) != 1:
        raise ValueError("an update case must have exactly one supporting source")
    revision = hashlib.sha256(source.encode()).hexdigest()
    meta["knowl"]["source_refs"] = [f"wiki-filesystem:editorial-eval/article.md@{revision}"]
    return "---\n" + yaml.safe_dump(meta, allow_unicode=True, sort_keys=False) + "---\n" + body


def generate(knowl, case, policy, directory):
    workspace = directory / "workspace"
    wiki = workspace / "wiki"
    wiki.mkdir(parents=True)
    (workspace / "schema.md").write_text(policy)
    if "current" in case:
        page = wiki / case["page"]
        page.parent.mkdir(parents=True, exist_ok=True)
        page.write_text(fixture_page(case["current"], case["source"]))
        (wiki / "index.md").write_text(f'---\nokf_version: "0.2"\n---\n# Index\n* [Article]({case["page"]})\n')
    source = directory / "source"
    source.mkdir()
    (source / "article.md").write_text(case["source"])
    config = directory / "config" / "knowl"
    config.mkdir(parents=True)
    write_json(config / "config.yaml", {
        "runtime": {"providers": {"codex": {"type": "generic_acp", "generic_acp": {
            "cmd": ["callee", "bridge", "codex"]}}}},
        "knowl": {"provider": "codex", "workspace": {"path": str(workspace)}, "scope": "local",
                  "storage": {"type": "sqlite", "sqlite": {"path": ".knowl/knowl.sqlite"}},
                  "sources": [{"id": "editorial-eval", "type": "filesystem",
                               "filesystem": {"root": str(source), "include": ["article.md"], "flavor": "markdown"}}]}})
    result = json.loads(run([knowl, "--config-dir", str(config.parent), "run",
                             "--source", "editorial-eval", "--no-hierarchy"], directory, directory / "knowl.log"))
    write_json(directory / "run.json", result)
    ops = result["operations"]
    if ops["completed"] != 1 or ops["failed"] != 0 or ops["total"] != 1:
        raise ValueError(f"{directory}: expected one completed source operation")
    pages = {str(p.relative_to(wiki)): p.read_text().partition("\n---\n")[2] for p in wiki.rglob("*.md")
             if p.name not in ("index.md", "log.md")}
    if not pages or not all(page.strip() for page in pages.values()):
        raise ValueError(f"{directory}: missing generated article body")
    if "page" in case and str(case["page"]) not in pages:
        raise ValueError(f"{directory}: original article disappeared")
    return pages


def validate(grades, checks, pages):
    if not isinstance(grades, list) or len(grades) != len(checks):
        raise ValueError("judge did not return one decision per criterion")
    for i, row in enumerate(grades, 1):
        if not isinstance(row, dict) or type(row.get("id")) is not int or row["id"] != i or type(row.get("passed")) is not bool:
            raise ValueError("invalid judge decision")
        quote = row.get("evidence")
        if not isinstance(row.get("reason"), str) or not row["reason"].strip() or not isinstance(quote, str):
            raise ValueError("missing judge explanation")
        if quote and not any(quote in page for page in pages.values()):
            raise ValueError("judge quoted text absent from the generated pages")


def revise(policy, edits):
    if not isinstance(edits, list) or not edits:
        raise ValueError("expected targeted editorial changes")
    for edit in edits:
        old, new = edit["old"], edit["new"]
        if not isinstance(old, str) or not old.strip() or policy.count(old) != 1 or not isinstance(new, str) or old == new:
            raise ValueError("invalid or ambiguous policy edit")
        policy = policy.replace(old, new, 1)
    if not policy.strip():
        raise ValueError("empty revised policy")
    return policy


def stage(plan, action):
    out = Path(plan["out"]).resolve()
    if action == "init":
        out.mkdir(parents=True, mode=0o700)
        (out / "initial.md").write_bytes(Path(plan["schema"]).read_bytes())
        return
    rounds = sorted(out.glob("round-*"), key=lambda path: int(path.name.split("-")[1]))
    if action == "generate":
        policy = (out / "initial.md").read_text()
        if rounds:
            previous = (rounds[-1] / "schema.md").read_text()
            policy = revise(previous, json.loads(os.environ["EDITS"]))
            if any((r / "schema.md").read_text() == policy for r in rounds):
                raise ValueError("repeated policy")
        iteration = out / f"round-{len(rounds) + 1}"
        iteration.mkdir()
        (iteration / "schema.md").write_text(policy)
        evidence = []
        for i, manifest in enumerate(plan["cases"], 1):
            case = read_case(Path(manifest))
            directory = iteration / f"case-{i}"
            directory.mkdir()
            binary = shutil.which(plan.get("knowl", "knowl"))
            if binary is None:
                raise ValueError("missing Knowl executable")
            pages = generate(str(Path(binary).resolve()), case, policy, directory)
            evidence.append(dict(source=case["source"], pages=pages, checks=case["checks"]))
        if not evidence:
            raise ValueError("empty case suite")
        write_json(iteration / "evidence.json", evidence)
        print(json.dumps(evidence, ensure_ascii=False))
        return
    iteration = rounds[-1]
    policy = (iteration / "schema.md").read_text()
    if action == "grade":
        cases = json.loads((iteration / "evidence.json").read_text())
        grades = json.loads(os.environ["GRADES"])
        if not isinstance(grades, list) or len(grades) != len(cases):
            raise ValueError("expected a grade array per case")
        failures = []
        for i, (case, rows) in enumerate(zip(cases, grades), 1):
            validate(rows, case["checks"], case["pages"])
            failures.extend(dict(case=i, check=case["checks"][row["id"] - 1], **row)
                            for row in rows if not row["passed"])
        write_json(iteration / "grades.json", grades)
        write_json(iteration / "failures.json", failures)
        print(json.dumps(dict(policy=policy, failures=failures), ensure_ascii=False))
    elif action == "accept":
        if json.loads((iteration / "failures.json").read_text()) != []:
            raise ValueError("failed criteria")
        (out / "accepted.md").write_text(policy)
        print(out / "accepted.md")
    else:
        raise ValueError("unknown stage")


if __name__ == "__main__":
    stage(json.loads(Path(os.environ["PLAN"]).read_text()), sys.argv[1])
