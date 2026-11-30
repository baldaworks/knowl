---
apiVersion: callee.metalagman.dev/v1alpha1
kind: Script
spec:
  description: Run the accept editorial fixture step.
  env:
    PLAN: '{{ .Prompt }}'
---
python3 tools/editorial-eval/fixture.py accept
