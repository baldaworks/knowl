---
apiVersion: callee.metalagman.dev/v1alpha1
kind: Script
spec:
  description: Run the generate editorial fixture step.
  env:
    PLAN: '{{ .Prompt }}'
    EDITS: '{{ with .State.outputs }}{{ with index . "revision" }}{{ . }}{{ end }}{{ end }}'
---
python3 tools/editorial-eval/fixture.py generate
