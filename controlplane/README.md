# BCL control plane

The optional `controlplane` package layers release governance on signed BCL
bundles. It includes candidate submission, independent approvals, append-only
audit events, shadow comparison, deterministic canary routing, promotion, and
rollback. All endpoints are exposed by `Manager.Handler` as a standard Go HTTP
handler.

## Embed in a self-hosted service

```go
store := controlplane.NewMemoryStore() // single-process/local use
manager, err := controlplane.NewManager(store, controlplane.ManagerOptions{
    TrustedKeys:       []ed25519.PublicKey{trustedReleaseKey},
    RequiredApprovals: 2,
})
if err != nil { return err }

identity := controlplane.APIKeyIdentity{
    os.Getenv("BCL_PUBLISHER_TOKEN"): {Subject: "release-bot", Roles: []string{"publisher"}},
    os.Getenv("BCL_APPROVER_TOKEN"): {Subject: "reviewer", Roles: []string{"approver"}},
    os.Getenv("BCL_DEPLOYER_TOKEN"): {Subject: "operator", Roles: []string{"deployer", "auditor"}},
}
handler := manager.Handler(controlplane.HTTPOptions{Identity: identity})
```

For persistent deployments, create a `controlplane.PostgresStore` from an
already configured `*sql.DB`, call `Migrate`, and use that store instead. The
package intentionally does not choose or import a PostgreSQL driver. The
reference schema is in [`postgres/schema.sql`](postgres/schema.sql). Channel
updates and their audit events commit in one database transaction; optimistic
channel checks prevent concurrent deployments from silently overwriting one
another. Identity can be replaced with OIDC, SSO, or gateway middleware through
the `Identity` interface.

The same handler and `Store` interface can back a managed deployment. A hosted
operator can supply multi-tenant identity, secret management, backups, and
PostgreSQL without changing the decision engine or governance API.

## API

The handler serves `/openapi.json` and these versioned JSON routes:

| Route | Role | Purpose |
| --- | --- | --- |
| `POST /v1/releases` | publisher | Verify and store a signed candidate |
| `GET /v1/releases` | reader, publisher, approver, deployer, auditor | List releases |
| `GET /v1/releases/{id}` | reader or governance roles | Inspect a release |
| `GET /v1/releases/{id}/approvals` | reader or governance roles | Inspect approvals |
| `POST /v1/releases/{id}/approvals` | approver | Record an independent approval |
| `POST /v1/shadow` | reader or governance roles | Compare a batch against active behavior |
| `POST /v1/shadow/evaluate` | reader or governance roles | Evaluate one request against active and candidate bundles |
| `POST /v1/channels/{channel}/evaluate` | reader or governance roles | Evaluate using deterministic active/canary routing |
| `PUT /v1/channels/{channel}/canary` | deployer | Configure a rollout from 0 to 99 percent |
| `POST /v1/channels/{channel}/promote` | deployer | Activate a candidate with the required approvals |
| `POST /v1/channels/{channel}/rollback` | deployer | Restore the previous channel release or a named release |
| `GET /v1/audit` | auditor | Read governance history |

The submitter cannot approve their own release, and approvals from distinct
actors are required before promotion. Requests are bounded (32 MiB by default). Submit a bundle as
`{"bundle": <signed-bundle-json>}`. Shadow and canary operations do not write
raw inputs to the audit store. Optional telemetry receives only
`DecisionObservation`, which includes the input hash and result metadata.
Actions are dispatched only when an embedding application explicitly calls
`Manager.DispatchActions` with its own `ActionHandler`.

If release bundles reference Git or registry modules, configure `ManagerOptions.ModuleFetch`
with a module cache, timeout, and an explicit host allowlist for the deployment
environment. Custom dataset adapters remain governed by BCL's
`Options.AllowedDatasetAdapters` capability setting.

For self-hosted remote use, terminate TLS and provide a production identity
provider at the hosting boundary. `APIKeyIdentity` is a small integration
option, not a secret manager. The repository supplies the service components
and Postgres reference backend; managed hosting, tenant provisioning, and
operational infrastructure must be supplied by the deployment operator.
