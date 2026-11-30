---
apiVersion: callee.metalagman.dev/v1alpha1
kind: Router
spec:
  description: Select completion or policy revision from validated failures.
  route: '{{ if (fromJson .Input).failures }}revise{{ else }}finish{{ end }}'
  children:
    - ref: editorial/finish
      route: finish
      canEscalate: true
      input: All cases passed.
    - ref: editorial/revise
      alias: revision
      route: revise
      input: Revise the editorial instructions.
      params:
        evidence: '{{ (index .State.scripts "validation").stdout }}'
---
{{ .Input }}
