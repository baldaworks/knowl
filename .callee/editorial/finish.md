---
apiVersion: callee.metalagman.dev/v1alpha1
kind: Role
spec:
  description: Finish a verified passing evaluation.
  provider:
    type: codex
  permissions:
    mode: deny
---
{{ .Input }}
The validator confirmed every criterion passed. Escalate to finish the loop.
