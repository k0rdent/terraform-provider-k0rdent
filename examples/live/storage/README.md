# Live storage example

The cluster needs a default StorageClass or an existing StorageClass named
with `storage_class_name` (`TF_VAR_storage_class_name` when using
`make live-storage`). Use a class with the `Delete` reclaim policy so the
run can verify that deleting the claim reclaims its volume.

See [the live storage walkthrough](../../../TESTING.md#make-live-storage)
for the other prerequisites and the command to run.
