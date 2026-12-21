# k0rdent SDK lifecycle helpers

Run the [quick start](../README.md#quick-start) against the local fake.
You don't need a platform account.

The SDK composes the generated public API operations in `internal/k0rdent`.
For a create that must survive a process restart, keep the token in durable
configuration and reconstruct the same key on every run. The recovery helpers
live in `internal/k0rdent/sdk/recovery`.

## Recovering an interrupted network create

Suppose the platform accepted the first create and the process exited before
it saved the result. Bind `createNetwork` and `lookupNetwork` to the same
client, region, and project. Have `createNetwork` send the ID and the token in the `recovery.CreateTokenTag`
tag. On a successful read, `lookupNetwork` returns the ID, UID, and token
tag. On a 404, it returns `Found: false` without an error.

```go
key := recovery.CreateKey{
    ID:      recovery.DeriveCreateID(project, region, recovery.KindNetwork, token),
    Token:   token,
    Derived: true,
}
receipt, err := recovery.CreateOrAdopt(ctx, key, true,
    func(ctx context.Context) (k0rdent.NetworkEVPN, recovery.CreateIdentity, int, error) {
        return createNetwork(ctx, key.ID, key.Token)
    }, lookupNetwork)
if err != nil {
    return err
}
// On the restarted run, receipt.Adopted is true and the UID is unchanged.
return saveNetwork(receipt.Object)
```

With preflight enabled, the matching read avoids another POST. With preflight
disabled, the SDK sends the create and uses the read to resolve a 409. Inspect
a refusal with `errors.As` and `*recovery.OwnershipError`. For an untagged resource,
derive the ID the same way and leave the tag token empty in the `CreateKey`
and observed identity. The caller handles any settings changes after recovery.
Give every intended object its own durable token and reuse it for retries.
