# Distributed physical planning: properties, exchange and placement

Status: draft for design review. This describes a series, not an approved
implementation. Initial scope is analytical SELECT queries; existing local
query paths and distributed correctness constraints remain authoritative.

## Motivation and evidence

The logical optimizer currently chooses shuffle flags using cardinalities and
heuristics. `pkg/sql/schedule` selects eligible query workers, scan workers and
stage workers. The compiler then builds scopes and sometimes changes the
earlier strategy to satisfy execution restrictions. Neither stage has a
complete description of the actual distribution required by its consumer.

On a TPC-DS 1T plan inventory at revision `1b0fb08e35`, one CN and two CNs
produced identical logical plans for all 103 statements. Both used 14 cores,
55 GiB per CN, the same shared data and spill configuration. The physical
scope count increased from 1997 to 13619. In particular:

* Q51's three Window operators and FULL OUTER join each used 14 workers on
  one CN, but each used one coordinator worker on two CNs. The compiler
  changes the selected shuffle join because Window lacks remote encoding.
* 52 statements had 413 compiled single-lane merge/dispatch boundaries fed
  by multi-lane shuffle producers. Q64 had 32 such boundaries. These are
  static topology counts, not measured network traffic or elapsed time.
* Q4, Q11 and Q74 retained statically empty UNION ALL inputs. This is a
  separate logical simplification issue, not a reason to change exchange
  costing or infer emptiness from estimated zero rows.

The goal is to make the physical decision legal, explainable and cost-aware,
not to force every analytical operator onto every eligible CN. Do not regress
one-CN execution or transaction/ingress-affine paths. Do not require exact
statistics. Do not replace the logical optimizer or the scope runtime.

## Ownership and contracts

* Logical planner owns relational semantics, equivalence/lineage, expressions
  and estimated cardinality and width. It may suggest physical algorithms but
  does not commit a scope topology.
* Scheduler owns the admissible worker snapshot and hard placement constraints
  (query intent, draining state, pool membership, ingress ownership, DOP and
  resource limits). The optimizer may choose a subset, never expand the set.
* Physical planner owns query-local alternatives and chooses a legal stage DAG
  with explicit exchange requirements. All candidates are immutable during
  cost comparison. No network resources, goroutines or memory admission are
  acquired by this component.
* Compiler lowers the selected DAG into existing Scope, operator, dispatch
  and receiver primitives. It must establish or validate the promised
  properties and cannot silently turn a selected parallel stage into a serial
  one. If a capability proof fails before execution, use a legal alternative
  and retain the reason; never run an invalid candidate.
* Runtime owns pipeline lifecycle, actual query grants, backpressure, spills,
  receiver registration, delivery and terminal cleanup. Planning estimates
  never become reservations or weaken runtime resource enforcement.

## Physical properties

For each stage output, carry only facts needed to decide a legal consumer:

| Property | Meaning |
| --- | --- |
| Placement | Actual admissible owners; distinguish coordinator-local, remote-capable and owner-pinned state. |
| Distribution | Unknown, singleton, replicated, or partitioned by typed expressions. Object scan assignment is not proof of row-key distribution. |
| Bucket identity | Hash/range algorithm, equality and NULL semantics, bucket count, exact bucket-to-owner mapping and (for range) boundaries. Same key alone is insufficient for reuse. |
| Ordering | Ordered expression prefix, direction, NULL/collation semantics, and scope of order (per lane, partition, or global). |
| Completeness | Whether each logical partition is complete at an owner, including final versus partial aggregate state. |
| Parallelism | Physical lanes per owner, including consumers that must have one lane. Not equivalent to the number of selected CNs. |

Join output distribution requires type/lineage proofs for its join kind;
FULL OUTER JOIN cannot claim the nullable left key as the output owner key.
For example, a compatible coalesced equality key can represent ownership,
but that must be proven with unmatched and NULL rows. Projection can retain,
translate or invalidate properties, never manufacture them. A grouped aggregate
can be final locally only when all rows for its group belong to that owner.
Window can evaluate locally only when all rows for each PARTITION BY value
belong to one owner and local sorting supplies the required ORDER BY. A global
window is not a partitioned window. A partially computed window result is not
automatically mergeable.

Separate delivered properties from required properties. `Satisfies` uses
semantic expressions/lineage and exact owner identity; unknown means no proof.
For a consumer with multiple requirements, add explicit enforcers (local sort,
local exchange, gather, broadcast, or key repartition) and propagate their
delivered properties. A stage with a local dependency or nonremoteable operator
must remain on its owner until a legal materialized output boundary; having a
remote-capable downstream operator does not make the upstream subtree remoteable.

## Candidate selection and cost

Start with bottom-up alternatives for each physical stage, not an exhaustive
rewrite of the join order. Keep the existing plan as a legal reference when
possible. Enumerate only implementable alternatives: local execution,
distributed repartition, broadcast build, and proven distribution reuse.
For aggregates compare partial/final state transfer with row transfer; for
Window compare local partitions, distributed complete partitions and gather.
Do not add speculative operators that the executor cannot run.

Estimate output bytes using projected types and the stats estimate, with bounded
uncertainty. Estimate CPU work, storage reads/cache locality, exchange startup,
serialization and transfer, concurrent lane bottlenecks, build/sort state and
spill. For broadcast count actual receiving CN replicas, not worker count when
workers share a build. For repartition account for remote fraction, bucket skew
and reuse; receiver entries are a startup/resource estimate, not payload bytes.
Compare elapsed critical paths, rather than summing stages that overlap. Costs
must use the selected worker set and actual lane limits, not machine-wide cores.

### Resource topology and shared capacity (revision r2)

CN count is not a resource multiplier. A scheduler worker is an execution
address, not necessarily a physical host. In the current 129 experiment two
CNs have disjoint 14-core/55 GiB allocations on two NUMA nodes, but share the
same `/data3` NVMe, MinIO service and relay; CN-to-CN traffic uses a local
transport. The storage service and disk do not gain capacity when another CN
is selected. A real cluster can have independent local disks and CPU pools
while still sharing an object-store endpoint, a NIC or a network link.

The first read-only resource model consumes one immutable topology snapshot:

* Capacity groups identify real independently bounded resources. A group
  has an ID, units (CPU core-seconds or bytes), and a rate in those units per
  second. A worker's CPU demands may charge both its quota and a shared host
  CPU pool. Its object-read demands charge each bottleneck on its storage
  path (e.g. endpoint, disk, NIC). A directed exchange route charges its
  actual endpoint/link groups once each. Distinct work on a common group
  adds; duplicated membership of the same path does not multiply its work.
* The scheduler supplies admissible workers, with the topology adapter
  resolving stable worker/host/resource identities. Configuration and
  measured/calibrated sustainable rates are separate inputs. The 129 adapter
  is an explicit experiment snapshot; it must not infer a real cluster's
  shared or independent storage by comparing addresses or worker count.
  Unknown rate, work or route stays unknown. A zero *known* workload is
  different from unknown. A capacity is not a memory grant; existing runtime
  admission still owns hard limits. No new persistent state, RPC, tenant
  exposure, calibration service, or background worker is introduced here.
* Cost input is a legal physical alternative with work split by actual
  owners: CPU core-seconds, physical bytes read (after pruning/cache), and
  serialized bytes exchanged. Explicit blocking dependencies define regions
  of the DAG; streaming producer/consumer work within a region can overlap.
  Replica, serialization, spill and skew work must be charged to the owner
  that performs it; neither a receiver count nor logical row count alone
  measures physical transfer. Memory capacity checks and unknown semantics
  stay owned by the existing legality/admission layer.

For each resource group, total its work across the candidate, then divide by
the group capacity. Within a region, take the maximum resource time, not a
sum of overlappable resources. For known blocking predecessors, accumulate
the longest path of region lower bounds. The candidate's resource/critical
path lower bound is the maximum of these two results:

```
group_floor[g] = sum(region_work[g]) / capacity[g]
lane_floor[stage,owner] = cpu_work[stage,owner] / max_cpu_lanes[stage,owner]
region_floor[r] = max(work[r,g] / capacity[g], lane_floor[stage,owner] in r)
query_floor = max(max(group_floor), longest_blocking_path(region_floor))
```

Stages with an explicit finite CPU lane restriction submit separate work
items; aggregate observations without a stage lane bound still supply only
a resource floor. Lanes are upper bounds on simultaneous work, not measured
average CPU usage. Distinct stage work still charges the shared CPU groups;
the lane constraint does not reserve or duplicate CPU capacity.

This is a capacity floor under the supplied rates/work model, **not** a
complete elapsed-time predictor or upper bound; unresolved queue waits,
unmodeled sender lane limits, startup, sampling uncertainty and cache effects remain
visible gaps. Rates estimated from observed throughput are scenario inputs,
not proven physical ceilings. In shadow output report known components and
unknowns separately. Compare candidate floors and resource demands, but do
not select a production plan solely on a smaller floor. A credible elapsed
cost comparison must additionally model calibrated stage/lane costs and
critical-path interaction. With unknown topology, retain a legal fallback
instead of assuming separate capacity for each CN.

First implementation scope: a pure, query-local resource accounting kernel
in `pkg/sql/physical`, no dependency on execution or stored plans. Provide
explicit worker-to-group and directed-route bindings, work proportional to
regions, edges and resource memberships (plus diagnostic sorting), finite/checked
sums, deterministic diagnostics, context cancellation
and rejection of malformed/forward/cyclic blocking edges. The caller supplies
topologically ordered regions and at most the existing design's four legal
alternatives per stage. No runtime resource reservation, goroutine or service ownership.
The kernel neither constructs nor changes scopes. A lab-only replay adapter
will use the saved valid 1CN/2CN SQL alternatives, per-CN CPU and S3/RPC
observations, and vary *only* topology mappings/capacities. This distinguishes
known resource work from model error and prevents tuning query-specific
coefficients. Record any mismatch with real elapsed time as an unmet cost
model requirement, not a reason to alter the fixture.

Verification: equal work on a shared disk/endpoint must have the same aggregate
I/O floor before and after adding CNs; splitting that resource into independent
groups must reduce the floor only when the work is actually split. Shared NIC
read/exchange demands add; CPU quota/host limits, route deduplication, blocking
versus overlapping stages, missing topology and cancellation each have a
deterministic counterexample. Use the current 1T observed plans and metrics
to check same-machine envelopes, then replay the same alternatives with
explicit independent storage groups and constrained network routes. The
second topology is a **counterfactual review**, not a real multi-node
performance claim. Alternative plan/cost review is required before wiring
decisions to compile. This closes the resource accounting design for the
bounded private shadow increment (approved direction: current simulation
first, topology changes for later plan review); larger production selection
remains draft until stage estimation/calibration and physical properties are
reviewed. No release contract, wire format, memory admission or execution
behavior changes in this increment.

### Producer-local exchange observations (first diagnostic increment)

Doris and StarRocks separate data movement from operator computation and
pipeline dependency or backpressure waits. They compare physical alternatives
using CPU, memory and exchange work, rather than treating elapsed operator
timers as CPU demand. See [StarRocks CostModel](https://github.com/StarRocks/starrocks/blob/main/fe/fe-core/src/main/java/com/starrocks/sql/optimizer/cost/CostModel.java),
[StarRocks pipeline metrics](https://docs.starrocks.io/docs/best_practices/query_tuning/query_profile_operator_metrics/),
and [Doris CostModel](https://github.com/apache/doris/blob/master/fe/fe-core/src/main/java/org/apache/doris/nereids/cost/CostModel.java).

The 129 Q65/Q24a observation showed a local Shuffle consumer charging
waiting for its async producer as activity, a Connector charging channel
backpressure as activity, and distributed Dispatch with no exported payload
measurement. The immediate fix is to expose the missing diagnostics at their
existing owners. Do not change the statement resource/billing contract in
this increment. The planner must not consume the legacy active timer as CPU.

* Shuffle exposes elapsed routing (including its pool copy and lock work),
  consumer input wait, and producer output/backpressure wait. The producer's
  counters are written only by that producer, the consumer has its own input
  counter, and the existing producer completion barrier precedes publishing
  the counters in Reset. Synchronous shuffle uses the same definitions.
  Child execution is excluded from routing and producer wait. These are
  additive lane durations, not elapsed query time or CPU samples.
* Connector observes the wait for downstream signal capacity and the elapsed
  local enqueue (copy plus queue notification). Dispatch observes local
  enqueue, remote receiver registration, serialization, batch-credit reserve,
  and transport write durations separately. Serialization is performed once
  when the encoded buffer is reused; each successful write contributes the
  actual submitted encoded payload bytes, excluding protocol framing. Count
  complete batches only after every fragment has been accepted, count partial
  accepted bytes on errors, and never count rejected or retired receivers as
  delivered batches. These observations are totals at each dispatch sender,
  not per-destination measurements, exact bytes on the wire, or coverage of
  every remote result stream.
* Reuse the existing sparse per-operator `ExtraStats` export; no per-query
  Prometheus labels, new RPC, background task, resource grant, or changes to
  the producer/consumer protocol. Constant-size counters are cleared at the
  existing reuse/Reset boundary, and at most one small map is allocated per
  observed operator at publication. The instrumentation is per batch or
  blocking boundary, never per row. Unobserved paths remain unknown.

Verification uses existing direct-handoff, cancellation and remote-send
fixtures: prove routing and waits are distinguishable, producer results are
published after termination, use/reuse does not mix generations, and accepted
message lengths are counted exactly once across broadcast, fragmentation,
retirement or error. This is an observational bug-fix increment authorized
by the direction to learn from the two engines; production candidate selection
and further cross-stream metrics are outside this increment. The existing
resource model still compares only explicit work/capacity and blocking paths.
Future planning estimates should derive CPU work and exchange bytes with
physical properties, then use actual lane limits and shared resource topology.

Use finite estimates and conservative bounds for unknown stats; retain the
previous legal plan when cost uncertainty does not establish a meaningful
benefit. Bound search by a small fixed maximum number of nondominated alternatives
per stage, reuse equivalent property signatures, and bound planning time by the
existing query context. Tie-break deterministically. The first shadow model
will report estimates separately from observations; no coefficient will be
tuned against query identifiers or a single benchmark. Calibrate bandwidth,
startup and CPU on component measurements and matched actual stage metrics.

### Join exchange work: bounded shadow increment (r3)

`compileBuildSideForBroadcastJoin` first gathers the build scopes into one
source, then dispatches their complete stream to the builds on the probe
owners. This means the simple `(CNs-1)*build_bytes` model is incomplete when
build fragments originate on several CNs. Compare network work at an explicit
join boundary, with the upstream placement unchanged:

* Gather: move each input fragment to the chosen single join owner.
* Broadcast: retain probe owners; gather disjoint build fragments at the
  explicitly supplied collector, then copy the complete build once to each
  distinct probe owner. Charge both hops, including when the collector is
  outside the target set. Same-owner delivery is not network traffic.
* Repartition: both inputs use supplied source-to-target byte fractions. A
  missing source distribution means unknown, not uniform or zero. A uniform
  scenario is an explicit caller assumption. A source with certified already
  compatible complete buckets may supply identity routing; the cost kernel
  does not establish such a proof from keys, estimates or owner addresses.

The inputs are query-local estimates of disjoint payload by worker; the
outputs are directed `ExchangeWork` and delivered payload by owner for each
side. Delivered build bytes expose replication pressure, not a hash-table
memory upper bound or a runtime admission grant. The caller supplies only
candidate placements whose semantics/capabilities are legal; this increment
validates topology membership, uniqueness, conservation of repartitioned
bytes, numeric values and candidate shape, not SQL join semantics. Missing
evidence propagates; known zero can cross a missing route without adding work.
No new production selector, property proof, scan reassignment or execution
protocol. A one-owner gather at this boundary is not equivalent to re-planning
the whole query as a one-CN scan.

Use the existing `EstimateResourceBound` for network demand under the same
capacity topology as CPU/read work. It combines the work of both hops on
shared links without assuming they are fully blocking or fully independent.
Local copy, serializer CPU, build CPU/memory, skew within a CN, startup and
upstream changes are further costs, not free just because the wire estimate
is small. The current observation uses submitted payload bytes and decoded
batch sizes as distinct evidence, never the latter as exact wire bytes. The
replay may use measured batch width and explicit equal-share routing to
illustrate sensitivity, but cannot validate a pre-execution estimator using
its own actual cardinalities. Do not pick a plan on that basis.

The pure kernel owns no mutable cross-query state. Work and memory are
bounded by the supplied worker sets and directed routes (broadcast/repartition
at most source-count times target-count; no search across child combinations).
Context cancellation stops the estimate. Validation uses small independent
counterexamples for broadcast gathering/replication, nonuniform routing,
missing/invalid quantities, and the shared-link cost; replay real Q65/Q24
sender observations with explicit source and side attribution. This r3
increment is the bounded read-only continuation of r2; the larger feature
design remains draft, and production physical selection still requires
property/legality and calibration closure.

### Decision boundary and executable counterfactuals (r4)

A smaller network estimate or resource floor is not sufficient evidence for
replacing a plan. In particular, a broadcast build can duplicate CPU and
memory, change runtime filters, and lose a delivered partitioning. Keep the
following contracts independent in the query-local decision record:

1. **Legality:** the compiler/property owner certifies the candidate with the
   relevant downstream requirements. A false verdict carries its reason and
   no resource estimate is used to override it. Preserve a legal legacy
   candidate as the reference. Do not change a compiled join's shuffle flag
   after downstream reuse or runtime-filter planning without revalidating the
   affected properties; the experiment below changes the strategy at the
   ordinary planner owner before those decisions.
2. **Capacity:** each owner supplies a planning peak-memory envelope and its
   available budget. Missing evidence or a peak exceeding available capacity
   prevents selecting the alternative. This is a feasibility screen, not an
   admission reservation or an assertion that sampled statistics bound actual
   memory. Distributed builds must account for all concurrent allocations,
   replicas and the relevant spill capability, not just the payload size.
   The supplied per-owner allowances must already respect any shared host
   memory constraint rather than giving each CN the same full host budget.
3. **Cost:** use the shared-resource lower bound already computed from the
   candidate's regions. A complete calibrated elapsed upper estimate, under
   the same modeled inputs and topology, is optional and distinct from the
   floor. It must cover the residuals (startup, queueing, skew, local work and
   dependencies); a lower bound with a heuristic multiplier is not sufficient
   evidence for that contract. A missing required input remains unknown.
4. **Choice:** initially retain legacy unless a legal, capacity-feasible
   alternative has a complete modeled floor and a calibrated upper estimate
   strictly below the legacy's complete modeled floor. Compare qualifying
   alternatives by upper estimate, retain input order on equal estimates.
   Expose reasons for not choosing; do not invent a threshold or silently
   discard uncertainty. This deliberately conservative rule is the first
   review kernel, not a claim of optimal search or a public execution switch.

An exchange also has a candidate-specific sender lane capacity, distinct from
its host/NIC/link capacity. Bind a directed exchange work item to an explicit
sender capacity group when that restriction is modeled, retaining an unknown
rate until calibrated. Multiple
routes issued by one sender charge the same group; different senders may
charge independent groups while sharing the same physical link. Charge a
group at most once per hop, retain unknown network paths even when a sender
rate is known, and do not infer sender rates from nominal network bandwidth
or inclusive wait timers. The sender capacity is a plan restriction under the
supplied rate model, not a new hardware resource or memory reservation.

Use at most four candidates including the reference. No plan mutation, RPC,
runtime reservation, cross-query state or prepared-plan retention in this
increment. A real counterfactual uses the same binary, data, analyzed
statistics and worker set; select one alternative before downstream flags
are finalized, verify both resulting plans, compare complete SQL results,
and alternate runs while measuring CPU, exchange bytes, memory and wall time.
Actual elapsed time is an independent validation oracle, not an optimizer
input. Until calibration and property proofs are complete, the executable
counterfactual remains private lab-only code. The retained production kernel
must not select based on actual cardinalities or measured execution time of
that query. This is the bounded, read-only continuation requested for
executable validation and decision structure; production integration remains
the next reviewed design boundary.

### Real compiler inputs and bounded exchange comparison (r5)

The preceding ABBA establishes a real benefit of an alternative but cannot
use its executed rows as a planning input. Observe the existing inner-hash
join boundary after child scopes and projected slots are constructed, before
the join mutates those scopes. This increment is a read-only adapter to the
shadow kernel; enable observation only in the private compile inventory.

* Use `ProjectList` types after remap. Estimate dense vector cell bytes per
  row (the cell representation underlying `Vector.Size`, excluding varlen
  area and serialization overhead) and declared retained row width via
  `MaterializedDeclaredRowSize`. Keep both conditional payload estimates;
  neither is a measured wire width or a real memory upper bound. Do not
  interpret intermediate `Stats.Rowsize` or whole-table scan width as
  projected data. Unknown/default stats, invalid widths and overflow are
  unknown; estimated zero is not proof of an empty relation.
* Resolve the actual source scope owners against the selected CN snapshot.
  Sum their physical lanes for diagnostics, not for inferring row fractions.
  Reuse the ordinary compiler's owner identity and its gather collector
  rule (`newMergeScope` uses the current CN). Do not infer independent host,
  disk, NIC or remote memory capacity from CN identity. The local existing
  query budget snapshot, if present, is a hint only; observation must not
  open a resource generation or acquire capacity.
* For a fixed total estimated payload with unknown source fractions, derive
  the min/max remote work from possible source/target owners, including both
  gather and replication hops. A missing repartition fraction means its
  distribution is unknown, not 50%. Separately replay equal owner/target
  fractions as an explicitly labeled uniform scenario using the same
  `EstimateJoinExchange` accounting. The envelope is conditional on the
  supplied projected volume, not a statistical confidence interval or an
  upper bound on serialized bytes. For a known fixed routing map, preserve
  its fractions. Unknown bytes propagate except where zero movement is
  structurally proved.
* Surface a build resident *component projection* (retained declared rows
  plus the existing worst-key-width `EstimateStringHashMapSize` cell
  estimate) using estimated rows. Reuse the existing residual-inequality
  prefilter risk estimate when applicable. For uniform shuffle, account for
  each bucket's cell allocation, and for broadcast, one complete shared
  build per probe CN. This projection excludes other live data, skew,
  descriptors, auxiliary selection memory, spill and row-estimate error;
  it must not be substituted for the complete `MemoryEnvelope` required
  to select a production candidate.
* Restrict the first adapter to normal, simple multi-CN shuffled INNER
  hash joins whose inputs have ordinary scheduled owners, no pinned/recursive
  or local Window dependency, and positive DOP. Any excluded shape keeps
  the legacy decision with its reason. Gather and broadcast are conditional
  join-local configurations until downstream property and runtime-filter
  replanning is proved; report the cost scenarios but mark them ineligible
  for production selection. The shadow review consumes real inputs and
  preserves the legal reference when capacity, cost or legality is incomplete.

There is no query- or benchmark-specific rule, added public explain field,
background task, protocol, or change to the normal `compileJoin` path in
this increment. The private observer calls the adapter and records it for
every captured join; its temporary hook/export is not in the product tree.
Work is bounded by the join's slots, scope trees, selected owners and at
most three candidates. Validation: typed width and owner-attribution
counterexamples, unknown distribution and known zero movement, complete
build replicas and risk projection, and an actual 1T compile inventory with
the prior Q24/Q65 observations as an independent oracle. This scoped shadow
adapter is the approved direction of the continuation; the production
property/selection integration remains a distinct design review boundary.

The uniform scenario is useful for finding alternatives to measure, not for
selecting them. An independent measured counterexample has both inputs
range-scanned on the join key (one through a key-preserving broadcast join).
Its repartition largely routes within the originating CN even though the
uniform scenario predicts a large cross-CN transfer. Broadcast duplicates
the build and increases observed work and elapsed time. This is a real
distribution difference, not a row-width calibration error.

The next cost input is delivered range locality. Derive scan owners from
the actual `CNCNT`/`CNIDX` mapping and the scan routing convention; derive
join owners from the exact execution bucket mapping and typed boundaries.
Preserve key lineage through projections, filters and proven local joins.
`ObjectRangeBucket` chooses an owner using a sort-key zone-map midpoint,
not a guarantee that every row belongs to that owner's interval. Matching
sort-key names or the `Range` flag therefore cannot prove a zero exchange.
Only count an object as wholly local when its complete key bounds (and
NULL handling) fit the target owner's routing interval; treat overlapping,
appendable, unproved or unavailable objects separately. Range expansion is
currently deferred to reader construction, so an observation before that
point must not treat unavailable object bounds as a known byte fraction.
Reuse metadata already available to the scan/statistics path and preserve
the uncertainty envelope when coverage is incomplete. Do not introduce a
second scan merely to optimize a join. Before choosing a different join
configuration, also regenerate the shuffle-specific build-ready PASS
dependency and any downstream distribution consumers; this dependency is
not interchangeable with an optional selective runtime filter.

### Equivalent shuffle keys and range affinity (r6, shadow input)

Choosing Broadcast is not the only way to reduce cross-CN traffic. A hash
join with multiple ordinary equality predicates can partition on any admitted
equality key while retaining all predicates in the hash lookup. The current
planner prefers proven reuse, then the first eligible condition; predicate
order alone does not represent existing scan locality. Before altering the
join algorithm, compare the admitted keys using the delivered input layout.

The first read-only affinity input uses the finalized plan and actual child
scopes, not the transient first shuffle-planning pass (a small Hybrid child
can be disabled by the second pass). Trace a bare typed output column through
projections, filters and probe-preserving non-shuffled INNER joins to an
ordinary range scan. Require each output scope to retain that scan as its
source and the actual scan `CNCNT`/`CNIDX` mapping to cover the selected
join owners in order. A gather, missing/mismatched owner, computed key,
shuffle, aggregate or unproved lineage supplies no affinity evidence.

The affinity record identifies a candidate key and its source scans, their
range metadata, and actual owner layout. No claim of zero remote bytes is
made: object midpoint assignment, range boundaries, skew and NULL rows still
matter. The reference is never replaced merely because both keys have range
scans. Compare alternatives experimentally at the existing early shuffle-key
selection owner, preserving hash predicates, RF dependencies and downstream
reuse. A future consumer that changes the physical key must revalidate such
reuse and its routing bounds. No persisted state, new read, protocol, public
configuration, per-row work or normal execution change belongs to this
shadow increment. Its cost is bounded by the number of equality predicates
times lineage depth and source scopes; types and owner identity are checked
at the compiler's actual projection boundary.

### Executable equivalent-key comparison (r7, private validation)

Use the finalized child scopes and real query-worker order. Form a candidate
range shuffle by applying the probe scan's existing range metadata to another
bare, same-type integer equality. Preserve all ON predicates, join algorithm,
number of owners, DOP, receiver count and the existing shuffle-ready RF pair.
Reuse the planner's existing per-key eligibility check. Do not change the
logical plan object: a compile-local node/statistics copy is the source for
both shuffle arguments, hash build and probe. Reject a candidate if any direct
consumer can reuse the original layout, if the join is not a normal simple
INNER hash join, or if the actual inputs have pinned/local-only dependencies.
Single-CN, TP, prepared, expression keys and unknown placement keep the
reference. This restriction avoids changing the retry's logical state or
requiring a new property invalidation protocol.

Calculate an explicit **uniform integral key-domain scenario**, distinct from
uniform source-owner traffic. Normalize signed/unsigned values to ordered
integer intervals. Use the existing range routing helper's typed histogram
cuts or its exact min/max integer step, and group consecutive target buckets
by owner (the actual execution mapping). Given source domain and source cuts,
intersect each source owner's key interval with its target interval to compute
local fraction; charge the complement as remote, including differing cut
positions. Also estimate the largest target bucket and owner fraction on the
same domain. These are conditional key-value fractions, not observed row
shares: object midpoint assignment, filters, hot keys, duplicated rows, stale
stats and NULLs can invalidate the uniform scenario. If usable exact routing
metadata is missing, keep locality unknown and separately retain the existing
equal-owner transfer scenario. Do not convert unknown into a zero exchange.

Use the projected dense and declared payloads of both inputs and choose a
private trial only if both scenarios reduce total transfer. Preserve the
legacy key on ties or incomplete input, and reject a scenario that places
an entire input in one bucket. Report the expected resident component
per bucket/owner and the same total-row risk case; do not treat them as a peak
memory bound or assume a remote CN grant. The unchanged real admission/spill
paths and per-CN experiment guard remain authoritative. Alternative key
choices are evaluated only in the private compiler validation consumer until
the wider evidence and risk review is complete. The strict production
alternative selector still requires complete resource/capacity evidence;
this trial does not relax that contract.

Compared with a new broadcast decision, this retains the existing RF dependency
and number of builds; compared with a logical predicate-order rule, it has the
actual owner topology and leaves the one-CN plan unchanged. No added data IO,
runtime operator, protocol, global state or public setting. Work is bounded by
the number of eligible predicates and routing buckets. Validate the arithmetic
against actual bucket routing, missing/misaligned layouts, skewed domain,
overflow and reuse controls. Compile the complete TPC-DS inventory; exercise
the automatically selected alternatives and unchanged controls on the same
two-CN instance, with result hashes, elapsed time, CPU, network and memory.
Keep one-CN TPC-H plan replay unchanged. This phase is a private executable
experiment, not approval for default production selection.

The executable comparison validates the two-sided range opportunity, including
the same result, unchanged build count and reduced wire payload, but also
finds one-sided alternatives which reduce almost all measured cross-CN traffic
without reducing elapsed time. Consequently the conditional transfer estimate
must remain a work input, not a substitute for the resource/critical-path
decision. Keep one-sided unknown distributions out of default selection;
the remaining cost gap needs delivered shuffle-output properties, per-stage
blocking/overlap and calibrated sender/IO capacities. Do not turn measured
success or failure of a named query into an admission threshold. The normal
compile path is unchanged by this trial; only the private consumer can apply
the compile-local node copy.

### First default physical decision: equivalent range keys (r8)

Move the equivalent-key choice to the normal join lowering boundary, after the
query workers and child scopes have been selected. The policy in `sql/physical`
consumes typed candidate costs; `compile` adapts existing logical statistics and
scope properties and lowers the selected compile-local node. This establishes
one production decision owner without changing the logical plan or scheduling
another set of workers. No special SQL, session setting, trial marker, or new
execution operator is required.

Only compare legal candidates in the same execution family as the reference:
normal simple INNER range shuffle, identical join predicates, owners, lanes,
build count and RF readiness dependency. Retain the reference for reuse,
pinned/local-only inputs, prepare, single CN and unknown placement. Require
range evidence on both inputs of the alternative, a nondegenerate bucket
scenario, and strictly lower dense and declared transfer estimates. Both the
estimated resident component and the all-rows-in-one-bucket component scenario
must fit the local query ceiling/remainder, obtained read-only from the same
memory policy that admission uses. These are scenario checks, not a grant,
remote resource guarantee or elapsed-time bound; admission and spill continue
to own real execution memory. Unknown evidence or no dominating candidate keeps
the reference. No new coefficients or query-specific thresholds.

Review decision: proceed with this limited default consumer rather than the
one-sided experimental policy (measured transfer savings but possible latency
regressions), or a global physical CBO (requires more delivered-property and
capacity evidence). Other algorithm/placement alternatives retain their strict
review gate. Selection is query-local, bounded by the existing predicate/lineage
and routing-bucket search, with no new shared state or wire/persistence change.
Validate actual default lowering, unchanged legacy choice for missing evidence,
reuse and capacity counterexamples, one-CN plan equality and real two-CN SQL
results/traffic/elapsed time. Passing model tests alone is not delivery proof.

### First physical optimizer increment: read-only alternatives

Use post-remap logical nodes and query-local, typed edge slots as the input to
the first shadow pass. A slot is `(producer node ID, output column index)`
within one plan; projected aliases are translated only for direct column
references with preserved type and equality semantics. No expression-text
comparison, estimated NDV equality, or matching column names establish reuse.
Nontrivial expressions, casts, grouping sets and unsupported join kinds drop
the property until a specific semantic proof exists. The existing compatible
COALESCE/full-join proof is a useful future rule, not an implicit default.

The proposed in-memory stage record has a node ID, input edges, delivered and
required properties, candidate worker set, exchange kind, legality reason and
cost terms. The property record contains a distribution kind, ordered key slot
list, exact bucket layout descriptor (algorithm and boundaries), worker/lane
assignment, completeness, and order prefix. It is internal Go state, not a
protobuf/catalog field. The existing `schedule.Worker` identity and the
shuffle routing implementation are the authorities for worker/bucket identity;
do not independently reimplement range-boundary rounding or hashing.

For the first increment, keep the logical topology fixed. Process each node
once, in dependency order, and compare at most four candidate placements
(legacy, local/gather, repartition, broadcast/reuse as applicable); do not
enumerate Cartesian combinations of child candidates. At most four records per
node, with key/order lists bounded by the node's expressions. Abort shadow
analysis on context cancellation or malformed/missing metadata. Log/report an
unknown proof instead of inventing an alternative. This intentionally trades
optimal search for a bounded and reviewable initial cut. A later optimization
pass can retain multiple nondominated child deliveries when there is evidence
that the larger search pays for itself.

Costs are reported as components with input confidence, not one unexplained
score. A simple two-CN example: for unpartitioned inputs of estimated sizes
`L` and `R`, symmetric repartition has an approximate remote payload
`(L+R)/2`, while directly replicating build fragments has `R`. MO's current
gather-then-broadcast path also charges the gather described in r3. These are
only traffic models;
memory admission, actual owners, reuse, skew, startup and sender saturation may
reverse the choice. A missing reliable output width produces an unknown byte
estimate. In particular, `Stats.Rowsize=100` is often a fallback for
intermediate nodes, not measured communication width. Use typed projected
width bounds (reuse `plan.MaterializedDeclaredRowSize` for declared retained
width, not as an exact wire size) and report uncertainty. Use the existing
`ExecutionResourceGeneration.AvailableMemory` snapshot for a local capacity
hint; it is not a grant and must not replace admission. For a residual
inequality, preserve the separation already present in
`residualInequalityBuildCapacityBound`: expected build output is a cost input,
prefilter output is a conservative capacity input. Use sender-local payload
observations and RPC byte counters to calibrate on real runs. The first shadow
pass never changes execution and therefore can be evaluated without choosing
a speculative cost constant. It must match existing reuse decisions when the
proof is complete and expose the missing property when they disagree.

The first consumption boundary will be the already-supported join shuffle
placement. The compiler must verify the requested bucket mapping and actual
scope owners before reuse. An unknown or lost property requires the existing
safe redistribution or gather path, not a partial final result. This limits
the first production change to a known existing consumer before migrating
Group and Window. Physical properties do not bypass current correctness
guards such as nonremoteable operators, pinned inputs or invariant diagnostics.

## Execution capability work, independently staged

1. Restore existing local parallelism after a completed local Partition/Window
   in multi-CN queries. This is a focused correction: no new remote encoding,
   partition semantics or communication protocol. The local completion and
   ownership preconditions, not global CN count, decide reuse.
2. Distributed Window: repartition on the complete window partition key when
   needed, or retain distribution when a proof exists; sort and evaluate each
   complete partition at its owner. Use the existing bounded shuffle/dispatch
   and execution admission path. A Window wire representation must serialize
   all expression/frame/types/spill configuration (never live state); encode
   and decode reconstruct the same operator and use the normal operator
   prepare/call/reset lifecycle. A global window remains gathered unless a
   separately proven distributed algorithm exists. No on-disk/catalog changes;
   MatrixOne uses full-cluster shutdown upgrades. The remote representation,
   memory budget division and integration tests require their own design
   closure before production implementation.
3. Exchange: first quantify the cost of the current one-lane sender boundary.
   Compare keeping one sender, parallel streams with explicit producer
   identities, and CN-level multiplexing. All must preserve row routing,
   backpressure and per-producer ordering/terminal semantics. Do not simply
   remove the compiler merge/panic guard. Existing registration associates one
   receiver UUID with a producer; changing producer multiplicity requires
   explicit registration ownership, bounded credits, exact END accounting,
   cancel/error propagation and cleanup. Choose the transport work only after
   profiling and a protocol design review.

### Window execution closure to design next

The current `window.Window` contains `WinSpecList`, `Fs`, materialized
`Aggs`, `PartitionTopN`, and `SpillThreshold`, plus a query-owned runtime
container. Its clone path in `compile/operator.go` already transfers those
configuration fields. The missing remote instruction should transfer the same
configuration, using existing `pipeline.Aggregate` and the paired
`convertToPipelineAggregates`/`convertToAggregates` helpers for evaluated
aggregate configuration. Do not reevaluate coordinator-bound aggregate
configuration on a remote CN or serialize live container/vector/mpool state.
The decoder constructs a fresh operator; ordinary `Prepare` materializes
runtime frames, and existing query lifecycle owns `Reset`/`Free`. Until the
frame/session semantics are proven, restrict distributed selection to the
existing simple column/literal window capability and non-prepared AP paths.
The same semantic guard must be used for all equivalent queries.

The physical path is `final keyed producer -> compatible local sort ->
Partition -> Window -> next consumer`. An existing complete group bucket is
the natural owner, provided the window partition key contains its routing
key with matching equality semantics. If ownership cannot be established,
perform one explicit exchange at a legal boundary, or use the existing gather
fallback. In the first implementation restrict to final (not partial) group
outputs and existing supported key types. Reuse the group/join ownership
proofs in `window_group_partition.go`, but replace the implicit one-CN
assumption with an exact delivered-layout proof. Do not permit cross-CN
shipping of a local-state dependency. Per-owner memory admission and summed
spill thresholds must be derived from the actual selected lane count, not
re-multiply the original query-wide window budget by CN count. Validate global
windows, unmatched/NULL join rows, identical key with incompatible mapping,
projection dropping a key, one-/two-CN results, remote operator serialization,
early cancellation and configuration/frame reconstruction independently.

For Q51 this targets a specific necessary property: both sales streams
grouped by (item, date) must deliver complete item partitions; after the
windows they can join on (item, date) at compatible owners; the final window
needs a proved coalesced item key. It does not require a query-specific rule,
hard-coded date ranges, an assumed unique item count, or exact NDV estimates.

## Rollout, bounds and validation

Phase A is an offline/observational plan inventory and calibration. Phase B
introduces a query-local shadow physical selection, with no changed execution;
explain both selected and existing legacy strategies and the reason for any
missing proof. Phase C consumes decisions for one supported stage family at a
time; retain a legal legacy fallback while coverage is incomplete. No persistent
stats/schema change, new long-lived worker or external service is required.
The planner consumes existing session and scheduler constraints, not new
privileges or cross-tenant input. Bound alternative count and metadata to query
size. Discard query-local state on compile failure, cancellation, or retry;
do not retain it in prepared plans unless topology-sensitive state is rebuilt.
No runtime fallback after a partially executed stage: use existing query
failure/cancellation semantics. Remove legacy duplicate decisions only after
the new owner covers the corresponding path.

Validation: typed property satisfaction and counterexamples (bucket mismatch,
NULL/unmatched rows, partial aggregation, projection, pinned and remote
operators); deterministic scope placement; real one-/two-CN SQL result
comparisons; exchange/Window end, error, cancel and memory bounds where the
runtime changes; per-stage actual rows/bytes, CPU, queue waits, spill and peak
memory. Use the existing 103-statement inventory to detect changes and targeted
TPC-DS scale tests to establish benefit, with one-CN TPC-H plan/result controls.
Performance acceptance is reduced measured critical-path time without new
correctness or resource failures, not a target scope count or a forced CN count.

## Alternatives and review decisions

* Keep per-operator compiler heuristics: lowest implementation cost, but no
  shared proof or cost model and continued silent placement changes. Retain
  only as the fallback and for constraints not yet modeled.
* Replace the logical planner with a full memo-based optimizer (the Cascades
  approach): supports global alternatives, but substantially larger migration,
  cardinality, rule, and testing surface. Not required to fix the observed
  physical placement problem.
* Add a query-local physical property/cost layer after the logical optimizer:
  selected direction, incremental, compatible with the existing scheduler
  and compiler. This follows the established distinction between required
  physical properties and enforcers in Graefe's Cascades framework, without
  requiring a full memo engine in the first increment.

Open design decisions before production implementation: exact typed property
representation after column remapping; candidate and planning-budget policy;
stage boundary representation and validation interface; calibration/uncertainty
rules; separate remote Window and exchange protocol designs. The initial
local bug fix is independent of these decisions. Do not approve the larger
feature until the above choices and their review record are closed.
