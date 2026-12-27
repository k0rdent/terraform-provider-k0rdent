# Lifecycle models

[The mapping](mapping.json) ties model actions, phases, remote states and fields to named Go
functions and replay tests. Each entry uses `package/directory#Function` or
`package/directory#Type.Method`. Run `go test ./formal/drift` to check that the
declarations exist and that each model item has a mapping. Moving a declaration within its package or editing its
body keeps the mapping valid. A rename, deletion or move to a different
package requires updating the corresponding entry. Adding or removing a model
item also requires updating the mapping.

The formal CI job runs TLC and replay tests to check behavior after code or
model changes. [Known failures](known-failures.txt) record the replays expected
to fail. Remove the matching entry when its replay passes.
