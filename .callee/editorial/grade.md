---
apiVersion: callee.metalagman.dev/v1alpha1
kind: Script
spec:
  description: Run the grade editorial fixture step.
  env:
    PLAN: '{{ .Prompt }}'
    GRADES: '{{ index .State.outputs "judgment" }}'
---
python3 tools/editorial-eval/fixture.py grade
