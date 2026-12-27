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

## Create reservations

[CreateReservation.tla](CreateReservation.tla) models the reservation files that
keep one CLI run from creating a derived ID twice. The passing check depends on
these conditions, and the [model tests](models_test.go) require a counterexample
without each of the first five:

- Checks of a released lease don't disturb each other.
- A create of an ID that state already holds stops, under any provider alias.
  A saved plan applied by another CLI process only had a warning at plan, and
  the model doesn't cover it.
- A create token belongs to one configuration.
- Nobody deletes the reservation directory during a run.
- A run on another host or in another PID namespace doesn't wait over seven days
  between plan and apply. A longer wait can lose the run's directory. A reused token
  can then put one object at two addresses. The other safety properties still
  hold.
- Every object in state has a create receipt. An imported object has none, so
  another provider alias can miss its ID.

The model has no deletes. It doesn't cover a POST that lands after a later object
with the same ID was destroyed, or the release of a reservation by a destroy.
