# Architecture decision records

ADRs record decisions that span many files, with their reasons and the alternatives rejected. A code comment that would repeat one points to it instead. Go doc comments and line-level comments keep the reasons specific to one function or statement.

| ADR | Decision |
| --- | --- |
| [0001](0001-generated-client-types.md) | Keep generated API types and operations canonical |
| [0002](0002-client-errors.md) | Keep the hand-written client error surface narrow |
| [0003](0003-provider-owned-lifecycle.md) | Keep lifecycle policy in the provider |
| [0004](0004-create-ownership.md) | Resolve uncertain creates through ownership evidence |
| [0005](0005-terraform-plan-and-state.md) | Preserve Terraform plan and state consistency |
| [0006](0006-deterministic-catalogs-and-paging.md) | Make catalogs deterministic and page completely |
| [0007](0007-sensitive-value-boundaries.md) | Keep sensitive values out of persisted and logged surfaces |
| [0008](0008-lifecycle-admission.md) | Admit lifecycle changes before writing |
| [0009](0009-tags-and-metadata.md) | Define ownership for tags and metadata |
| [0010](0010-acceptance-fake-fidelity.md) | Make the acceptance fake disagree with the provider when necessary |
| [0011](0011-public-provider-identity.md) | Keep public provider identity stable |
| [0012](0012-repository-quality-gates.md) | Put compatibility rules in executable repository checks |
| [0013](0013-resolved-provider-configuration.md) | Resolve provider settings before building the client |
| [0014](0014-provider-transport-isolation.md) | Isolate each provider's HTTP transport |

A new ADR takes the next number. A superseded one stays, with its status naming the ADR that replaced it.
