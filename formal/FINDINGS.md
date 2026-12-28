# Open findings

## Interrupted instance group replacement

A runner can stop after it deletes the original instance group and before
it saves the replacement's UID. The platform may accept the replacement
after the interruption, or the response may never reach the runner.

A retry can then encounter a group with the requested ID. Another workspace
could have created it. Instance groups have no durable create token, so the
provider cannot establish ownership from the ID alone. The retry reads the ID
before it creates, sends nothing and fails with the group's UID. Once the
operator knows whose group it is, `adopt_uid` with that UID takes it over. See
[recovering an interrupted replacement](../docs/guides/apply-lifecycle.md#recover-an-interrupted-instance-group-replacement).

### What the model assumes

[PoolScale.cfg](PoolScale.cfg) sets `DurableReplacement` to `TRUE`.
[PoolScale.tla](PoolScale.tla) uses that assumption when checking
`NoOrphan`. The [model tests](models_test.go) also run with the assumption
disabled and require a counterexample. A successful model check alone
cannot establish automatic recovery for instance groups.

## How to check a reported failure

1. Find the seed and test name in [known-failures.txt](known-failures.txt).
   The cases under `[every seed]` run with each seed.
2. Use the [formal CI job](../.github/workflows/ci.yml) for that seed.
   Inspect the corresponding `known-failures-*.log` in its replay artifact.
3. For [replacement timing](../internal/provider/pool_replacement_model_internal_test.go),
   check that the admitted group kept its UID and that the next apply sent
   nothing and named it. For [scale replays](../internal/provider/group_scale_replay_internal_test.go),
   compare the requested writes and final state with the model.

The [replay harness](generate_test.go) checks the failure text and rejects
an unexpected pass. Investigate any change in the failure first. Remove a
case from the list only after the recovery test passes and an unrelated
group with the same ID still cannot be claimed.
