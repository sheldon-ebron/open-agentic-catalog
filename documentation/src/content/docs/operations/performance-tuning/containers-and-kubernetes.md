---
title: Containers and Kubernetes
description: Decide whether a slow API or worker needs a resource change, better traffic distribution or more capacity in a shared dependency.
---

## Check the running container

Use your container or cluster monitoring for effective CPU and memory limits, CPU throttling, working set and restart reasons. Check the API and worker separately over the slow interval. In Compose, inspect the running container. With Helm, inspect the resources admitted on the running Pod.

| What you observe | Change to evaluate |
| --- | --- |
| API CPU is throttled as request latency rises | Check that traffic reaches each ready replica and the writer has headroom. If the serving APIs are CPU-limited, test more CPU or another API replica. |
| A worker restarts during a burst | Check whether it was killed for exceeding its memory limit. Compare its working set with the [Go live heap after garbage collection](../observability.mdx#go-runtime-metric-inventory) on the same worker before the restart. If concurrent Jobs drive the peak, test fewer simultaneous Jobs and check that the queue still drains. |

## When adding API replicas changes little

Compare demand with correct reads completed per second and latency through the normal client route. If clients already receive every requested page within their objective, throughput can stay flat after a scale-up.

If requests still queue or time out, check each stage of the scale-up.

1. **Pending.** Read the Pod scheduling events. Compare its CPU and memory requests with allocatable capacity and check placement constraints. Add eligible node capacity if the Pod cannot fit. See [replica placement](../deployment.mdx#plan-replicas-and-availability).
2. **Running.** Check readiness and the Service's ready endpoints. Compare request rates per API. If new Pods receive little traffic, inspect ingress routing and client connection reuse.
3. **Serving reads.** If traffic is distributed and APIs have spare CPU, inspect the [PostgreSQL writer and pools](postgresql.md). For hybrid Search, also check [embedding provider capacity](../plan-deployment.mdx#plan-for-hybrid-search).

If you use an external HorizontalPodAutoscaler (HPA), check its conditions, CPU requests and metrics availability. Budget writer connections at the HPA maximum, including rollout overlap. The chart supports fixed replica counts. The operator supplies the [API autoscaler and metrics provider](../deployment.mdx#use-an-external-api-autoscaler).
