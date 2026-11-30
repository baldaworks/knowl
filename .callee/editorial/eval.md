---
apiVersion: callee.metalagman.dev/v1alpha1
kind: Sequential
spec:
  description: Evaluate and save a passing local Knowl editorial policy.
  children:
    - ref: editorial/init
    - ref: editorial/rounds
    - ref: editorial/accept
      alias: save
  output: '{{ (index .State.scripts "save").stdout }}'
---
{{ .Input }}
