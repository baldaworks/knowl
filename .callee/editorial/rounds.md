---
apiVersion: callee.metalagman.dev/v1alpha1
kind: Loop
spec:
  description: Regenerate all cases and evaluate up to six policy candidates.
  maxIterations: 6
  onExhausted: fail
  children:
    - ref: editorial/generate
      alias: generation
    - ref: editorial/judge
      alias: judgment
      input: Evaluate the article bodies against the supplied sources.
      params:
        evidence: '{{ (index .State.scripts "generation").stdout }}'
    - ref: editorial/grade
      alias: validation
    - ref: editorial/decision
      canEscalate: true
      input: '{{ (index .State.scripts "validation").stdout }}'
---
{{ .Input }}
