# Workspace revocation and cleanup

**Status: proposed.** This feature is a prerequisite for tenant revocation in town.

## Current contract

Pestilence corrects drift for `RUNNING` workspaces. Its workspace delete path removes the namespace and its storage.
That path cannot stop a workspace while it retains data. Kubernetes garbage collection cannot decide whether a workspace may run.

## Workspace identity and scope

Each workspace must store a town `tenant_id` and an immutable town user ID as its `owner_id`.
A town tenant is an account boundary, not the Kubernetes namespace that pestilence creates for each workspace.
Tenant membership does not grant access to another user's workspace.

| Revocation | Workspaces to stop |
|---|---|
| Membership removal | Workspaces with the specified `tenant_id` and `owner_id`. |
| User disable or deletion | Workspaces with the specified `owner_id` across all tenants. |
| Tenant deletion | All workspaces with the specified `tenant_id`. |

## Revocation contract

1. Town must record revocation before it requests the workspace stop.
2. Town must check current access on new workspace requests, even when the workspace cookie is valid.
3. The workspace connection handler must close affected active sessions. ForwardAuth does not recheck open connections.
4. Town must deliver stop requests to pestilence through an authenticated service interface. It must retry failed deliveries.
5. Pestilence must persist the stop intent before it acknowledges the request or deletes a Pod.

Town owns the membership, user and tenant `DELETE` operations. These operations revoke access without waiting for resource cleanup.
The stop interface must authorise each caller and scope. A repeat request must not resume a workspace or delete retained data.
The [town interface](town-interface.md) must define the endpoint and response before implementation.

## Stop compute and retain data

1. Reject new starts and cancel queued starts for the revoked scope.
2. Make provisioning and drift correction honour the stop intent. Reconcile any workload created by an in-flight start.
3. Stop the workload that owns the Pod before the Pod can be replaced.
4. Request Pod deletion with `gracePeriodSeconds: 0` and a Pod UID precondition. The UID identifies the specific Pod instance.
5. Apply the same zero-grace request if the Pod already has a graceful deletion in progress.

Use zero grace for revocation, not for routine stops. Do not remove unrelated finalizers to force deletion.
Keep access revocation and execution status separate. The absence of a Pod object does not prove its process stopped.
If the node is unreachable, report execution as unconfirmed unless another source confirms the process stopped.

The stop path must retain workspace records, persistent storage and data subject to retention. A separate operation must purge data.

## Local implementation

`RequestStop` records `stop_requested` for one workspace ID. It does not change the lifecycle state or request a purge.
The store rejects retry and start transitions after this write. Reconciliation checks the flag again before it starts compute.
The intent loop retries stops, including after a restart. An in-flight start can leave compute for the next pass to stop.

The stop reconciler scales the root agent and broker Deployments and their verified ReplicaSets to zero.
It checks workspace labels and owner references before it deletes their Pods. It reports matching Pods with unverified owners.
It retains namespaces, claims and run records. It does not record confirmed execution status.

Worker Jobs, worker Pods and general orphan cleanup are outside this slice. No service route calls `RequestStop`.

## Reconcile left-over Pods

Pestilence must retry incomplete stops and find left-over Pods after a controller restart or a missed event.
Use workspace labels, owner references and durable workspace state to identify Pods that pestilence owns.
Remove terminal Pods in `Succeeded` or `Failed` phase and orphaned Pods when workspace state permits removal.
Do not delete a Pod if its workspace or owner cannot be verified. Report it for operator review.
Do not delete namespaces or persistent volume claims as part of this sweep.

Use Kubernetes [Job TTL](https://kubernetes.io/docs/concepts/workloads/controllers/ttlafterfinished/) for completed Jobs and their dependent Pods.
[Pod garbage collection](https://kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/#pod-garbage-collection) can remove terminal Pods, but does not enforce a workspace stop.
Do not add a dedicated cleaner service for this feature. Pestilence already owns the state that determines which workspaces can run.

## Acceptance checks

| Scenario | Required result |
|---|---|
| Revocation while a start is queued or in progress | Ingress denies access. Pending starts cannot recreate the Pod. Reconciliation stops any workload that an in-flight start created. |
| Revocation during an active workspace session | Ingress denies new requests. The open session closes. The client cannot reconnect. Pestilence requests zero-grace Pod deletion. |
| Revocation during graceful Pod deletion | Pestilence reduces the grace period to zero for the same Pod UID. A retry cannot delete a replacement by name. |
| Controller restarts before cleanup | Reconciliation removes verified terminal and orphaned Pods. It retains workspace data. |
| Pod disappears while the node is unreachable | Access stays revoked. Execution stays unconfirmed without evidence that it stopped. |
| Membership, user or tenant revocation | Only workspaces in the specified scope stop. Other workspaces remain accessible to their authorised users. |
