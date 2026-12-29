# Comparing the fake and real API shapes

See the [real API check](../TESTING.md#make-real-api-check) for running both
sides of this comparison. Acceptance tests use a fake, so fields absent from
the fake's responses can go untested. Comparing recorded shapes catches that
gap while also showing fields present only in the fake.

The recorder returns its listening URL on the first line of standard output.
It captures each method, path, status and the request and response JSON field
paths and types. Array elements share the path marked `[]`. JSON field values
are omitted. If an exchange cannot be written, the proxy fails that request
so a run fails if it would lose evidence.

The comparison groups the two recordings by method, OpenAPI path template and
HTTP status. For operations present on both sides it reports field presence
or a different type. An exception in `ci/fake-drift-accepted.json` names an
operation, the field path and the side that alone has it, or `type` for a
type difference. A field ending in an asterisk matches a prefix. The
exception records why the difference is expected, such as an optional field
missing from the fixture data. Full comparisons fail stale accepted entries
that match nothing. By contrast, partial comparisons only report unseen
accepted entries, since the absent operations may be outside their scope.

An exception with `"landscape": "hardware"` applies only to that real API run.
An exception with no `landscape` applies to both kind and hardware. The
hardware and kind runs each keep their own exceptions current.

An exception for `kind` leaves the same field under comparison on hardware.
Use that scope when kind lacks what produces a field the provider reads, such
as a cluster's endpoint. For content that an operator writes into the catalog,
name each path. A new key beside it is then a difference that somebody looks at.

A hardware run judges the comparison apart from the provider. See
[the hardware check](../TESTING.md#make-real-api-check-hardware) for how to
judge a saved recording again.
