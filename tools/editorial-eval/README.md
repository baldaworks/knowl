# Editorial prompt eval

Run `editorial/eval` from the repository root. Its native Callee Loop evaluates up to six policy candidates. Each visit regenerates every case through the Knowl source-maintenance pipeline in an isolated SQLite workspace. The Codex judge grades each article against its source and fixed rubric. A Script checks grade counts, types and quoted evidence. A Router sends failures to the revision Role. The next visit applies its targeted edits and regenerates all cases. After every case passes, the finish Role escalates and the final Script saves the evaluated schema locally.

Install Callee, an authenticated Codex CLI, Python 3 and PyYAML. Build Knowl and supply a local JSON plan, using a fresh output directory:

```sh
go build -o /tmp/knowl-editorial ./cmd/knowl
dir=$(mktemp -d)
cat > "$dir/plan.json" <<EOF_PLAN
{
  "knowl": "/tmp/knowl-editorial",
  "schema": "tools/editorial-eval/example/schema.md",
  "cases": ["tools/editorial-eval/example/case.json"],
  "out": "$dir/result"
}
EOF_PLAN
callee agent run editorial/eval --message "$dir/plan.json"
```

Paths in the plan resolve from the repository root. Each case names a Markdown source relative to the case file and gives an ordered list of checks. For updates, also supply the original OKF file in `current` and its wiki-relative path in `page`. The fixture rebinds its single source reference to the isolated filesystem copy. To use the Žanyl rubric, place `cases/zhanil.json` beside the authorized source.md and current.md.

The example deliberately seeds a bad instruction. Source text and generated bodies are sent to the configured Codex provider. Each round saves its candidate, generated pages, Knowl operation report, evidence, grades and failures. Success prints the local path to `accepted.md`. Budget exhaustion, provider failure or malformed grades fail the workflow. The input policy and the production workspace are untouched. Run the local fixture checks with `python3 -m unittest discover -s tools/editorial-eval`.
