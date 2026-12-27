# Workspace revocation and cleanup

Pestilence implements revocation for the separate Town account preview. The legacy path does not expose the revocation API.

## Workspace identity and scope

Town assigns stable, opaque identifiers to users and tenants. Use the UUIDs from the Town account store.
Send lowercase, hyphenated UUID text. The API rejects the all-zero UUID.

Pestilence stores the tenant ID and owner ID when it creates a workspace. Neither value changes later.
A Town tenant is an account boundary. `ws-<slug>` is the Kubernetes namespace for one workspace.
A tenant membership does not grant access to another user's workspace.

| `scope` | Target fields | Workspaces to stop and fence |
|---|---|---|
| `membership` | `tenantId`, `ownerId` | The specified owner in the specified tenant. |
| `owner` | `ownerId` | The specified owner across all tenants. |
| `tenant` | `tenantId` | Every owner in the specified tenant. |

Town must use `membership` for membership removal. It must use `owner` for user disable or deletion.
It must use `tenant` for tenant deletion. `ownerId` is the target user, not the caller.

The fence applies even if no workspace exists. The fence does not expire.
Town must not assume that it reopens when a user rejoins a tenant or an account becomes active again.
There is no reopen API. No old workspace resumes automatically.

## User and ingress requests

Send `Authorization: Bearer <user assertion>` on the existing user routes.
Use Town's regular Ed25519 signer. Use the following claims in the preview:

| Claim | Value |
|---|---|
| `alg` (header) | `EdDSA` |
| `iss` | `town` with the default configuration |
| `aud` | `pestilence-api` with the default configuration |
| `sub` | Town UUID of the user |
| `tenant_id` | Town UUID of the selected tenant |
| `iat`, `exp` | Required. `exp` must be after `iat` and at most 120 seconds later. |

Pestilence allows 60 seconds of clock skew. Town must check membership in the selected tenant before it signs.
The workspace create body stays unchanged. Do not send the owner or tenant ID in the body.
Workspace responses add `tenantId` and `stopRequested`. Stop intent does not change the lifecycle `state`.
A fenced create returns `409` with code `scope_revoked`. A stopped workspace cannot retry or start.

Workspace list, get and authorise require both IDs to match. Delete and retry also require both IDs.
The event and run APIs use the same user and tenant pair. Do not reuse a tenant assertion for another tenant.

Send `POST /api/authorize` with `{"hostname":"<workspace-hostname>"}` and the user assertion.
The `200` response contains `user`, `tenantId`, `slug` and `namespace`. `user` is the matching Town owner UUID.
The route returns `404` for an unmatched, stopped or non-running workspace.
Town must check current access on every new workspace request, including an edge request with a valid cookie.
Do not rely on a cached grant, bearer expiry or a Pestilence response to make account denial immediate.

## Revocation service API

Use the private Pestilence API. Town must send the service assertion only from its revocation delivery path.
Do not expose the service routes through the browser-facing Town proxy. Do not forward user assertions to these routes.

| Input | Value |
|---|---|
| Header | `Authorization: Bearer <service assertion>` |
| `alg` (header) | `EdDSA` |
| `iss` | `town` |
| `aud` | One audience, `pestilence-revocation` |
| `sub` | `town-revoker` |
| `iat`, `exp` | Required. `exp` must be after `iat` and at most 120 seconds later. |
| Clock skew | 60 seconds |

Use a dedicated Ed25519 key pair. Do not reuse the user or edge signer.
Keep the private key available only to Town's revocation delivery path.
Pestilence rejects the user key for revocation, even if a user token has the service claims.
The service credential can revoke all three scopes. It grants no user API access and no Kubernetes access.

### Commit a revocation

Send `POST /api/revocations` with `Content-Type: application/json`. For example:

```json
{
  "id": "f8ed5173-6549-42a4-9196-f5d53f2d39e4",
  "scope": "membership",
  "tenantId": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
  "ownerId": "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
}
```

Town must allocate a UUID `id` for each distinct operation. Omit any field that the scope does not use.
Pestilence treats an empty unused target as absent. It rejects unknown fields and non-empty targets outside the scope.

| Response | Meaning |
|---|---|
| `202 Accepted` | Pestilence committed the operation, creation fence and matching stop intent. |
| `400 invalid_request` | The body, operation ID or scope is invalid. |
| `401 unauthorized` | The service assertion is missing or invalid. |
| `409 revocation_id_conflict` | The operation ID already binds different scope fields. |
| `503 unavailable` | Pestilence could not confirm the commit. Retry with the same operation ID and scope. |

A `202` response sets `Location: /api/revocations/<id>`. Its JSON echoes the operation fields and adds `"status":"accepted"`.
A retry with the same ID and scope returns the same receipt. An overlapping operation can use a different ID.
A racing create either commits before the revocation and receives stop intent, or fails the creation fence.
The receipt confirms durable intent. It does not confirm ingress denial, session closure or process termination.

### Read committed intent

Send `GET /api/revocations/<id>` with a service assertion. It returns `200` with the operation fields and:

```json
{
  "status": "accepted",
  "execution": "unconfirmed",
  "workspaces": [{"id": "01JH5HTS73GG9SYAHGRQ16D64W", "slug": "gentle-otter-a8b4"}]
}
```

`workspaces` lists the matching records by ID, including retained tombstones. An empty scope returns an empty array.
The service returns `400` for an invalid ID, `401` for a bad assertion and `404` for an unknown operation.
A store failure returns `503`. Errors use the existing `{"error":{"code":"...","message":"..."}}` shape.

## Town delivery and session closure

1. Town must authorise each account change before it creates a revocation operation.
2. Town must commit the account change and its delivery record in one transaction.
3. Town must deny affected requests when that transaction commits. It must not wait for `202`.
4. Town must coordinate closure of affected open sessions. ForwardAuth does not recheck open connections.
5. Town must retry timeouts, transport errors and server failures with the same ID and scope.
6. Town must use a fresh service assertion for each retry. It must surface `400`, `401` and `409` for operator action.
7. Town must mark the delivery complete only after `202`. Completion records delivery, not stopped execution.

Town must wire its current account checks into the handoff and edge-cookie paths.
The connection handler must close affected connections and prevent reconnect through the current account checks.

## Compute stop and retention

Pestilence checks stop intent before it starts or reapplies a workspace. The store rejects start transitions after stop intent.
A start already in progress can create resources. The intent loop retries compute stop on later passes and after restart.

1. Scale the verified broker Deployment and ReplicaSets to zero before deleting their Pods.
2. Remove the verified broker RoleBinding in the workspace namespace. This withdraws the broker's worker permissions.
3. Scale the verified root agent Deployment and ReplicaSets to zero before deleting their Pods.
4. Suspend verified scarab worker Jobs before deleting their Pods. Finished Jobs cannot replace Pods and do not need suspension.

Pestilence requests Pod deletion with `gracePeriodSeconds: 0` and a Pod UID precondition.
It applies the same request to a Pod with a graceful deletion in progress.

A broker request already authorised by Kubernetes can race with the stop. The next pass checks for new Jobs and Pods.
Pestilence keeps the workspace records, namespace, persistent claims, stored results and run history.
Revocation does not request a purge. It does not cancel a separate workspace deletion that was already accepted.
Pestilence does not remove finalisers. Pod object deletion cannot confirm a stopped process, including on an unreachable node.

## Terminal and orphan Pods

Pestilence checks the namespace against the durable workspace slug. It checks labels and the controller chain before deletion.
Worker checks include the Job name and UID, the Job selector and the worker service account.
When a Job is missing, the worker Pod must still carry a matching Job owner reference and controller labels.
Pestilence checks any same-name Job before it treats a worker Pod as orphaned.

The drift sweep removes verified orphaned worker Pods in `Succeeded` or `Failed` with normal grace.
The stop loop can also remove verified active worker orphans with zero grace.
Scarab Jobs set [Job TTL](https://kubernetes.io/docs/concepts/workloads/controllers/ttlafterfinished/) to 300 seconds by default.
The TTL controller cleans finished Jobs and their dependent Pods. Pestilence does not remove those Jobs during its sweep.
Pods with unverified owners remain for operator review. The controller reports such Pods in its logs.
Pestilence does not infer ownership of orphaned root or broker Pods from labels alone.

## Preview deployment and cutover

1. Keep the legacy Town and Pestilence paths live on their existing database and hostnames.
2. Give the preview its own Pestilence database, Kubernetes deployment and workspace hostname suffix.
3. Isolate the preview cluster from the legacy cluster. The broker and reporting service names are currently fixed.
4. Enable `-town-accounts` on the preview. Set `-town-revocation-pubkey` to the mounted service public key path.
5. Mount the service key as PKIX PEM. Keep it separate from the key mounted at `-assertion-pubkey`.
6. Restrict the control plane service to Town and its runtime callers. Protect Town's connection with private, encrypted transport.
7. Start the preview with a new workspace and event database. Do not copy legacy rows, runs, namespaces or claims.
8. Route preview user traffic and revocation delivery only to the preview API. Do not fall back to the legacy endpoint.

The two flags must be configured together. Pestilence loads both verification keys at startup. Restart it to rotate a key.
Use a new user signing key for the preview. Use that key for the preview's workspace edge assertions.
Do not share a user signer, edge grant key or edge cookie key between legacy and preview.
Pestilence refuses to start if the database holds workspace records from the other identity mode.
A legacy `github#` owner does not imply a Town user or tenant. No migration or ownership transfer is defined.

### Kubernetes role-based access control

Update the pre-created roles before the preview starts. Preserve their namespace scope and the existing admission constraints.
The table lists verbs needed for stop and cleanup, not the full provisioning grant.

| Binding scope | Resource | Required verbs |
|---|---|---|
| Control plane ClusterRole | core `namespaces` | `get` |
| `pestilence-tenant` in each workspace | apps `deployments` | `get`, `patch` |
| `pestilence-tenant` in each workspace | apps `replicasets` | `list`, `patch` |
| `pestilence-tenant` in each workspace | core `pods` | `list`, `delete` |
| `pestilence-tenant` in each workspace | batch `jobs` | `get`, `list`, `patch` |
| `pestilence-tenant` in each workspace | RBAC `rolebindings` | `get`, `delete` |
| `pestilence-platform` in `scarab` | apps `deployments` | `get`, `patch` |
| `pestilence-platform` in `scarab` | apps `replicasets` | `list`, `patch` |
| `pestilence-platform` in `scarab` | core `pods` | `list`, `delete` |

Grant `patch` on the resources themselves, not only on `deployments/scale` or `replicasets/scale`.
Do not grant cluster-wide Pod or Job access. Town requires no Kubernetes credentials.

## Acceptance checks

| Scenario | Required result |
|---|---|
| Revocation while a start is queued or already in progress | Pending starts do not run. The next pass stops resources from a start that raced revocation. |
| Revocation during an active session | Town denies new requests and closes the session. Pestilence requests zero-grace Pod deletion. |
| Revocation during graceful Pod deletion | Pestilence requests zero grace for the original Pod UID. It does not retry by name. |
| Controller restarts before cleanup | Pestilence retries committed stops and cleans verified worker orphans. It retains workspace data. |
| Pod disappears while the node is unreachable | Access stays revoked and execution remains unconfirmed. |
| Membership, user or tenant revocation | Matching workspaces stop. Other workspaces remain accessible to their authorised users. |

Local tests check durable intent, controller decisions and Kubernetes API requests. They do not confirm browser disconnect or process exit.
Test those outcomes with Town, the connection handler and Kubernetes before cutover.
