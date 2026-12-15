// Copyright 2026 Matrix Origin
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package compile

import (
	"context"
	"math"

	"github.com/matrixorigin/matrixone/pkg/container/hashtable"
	"github.com/matrixorigin/matrixone/pkg/container/types"
	"github.com/matrixorigin/matrixone/pkg/pb/plan"
	"github.com/matrixorigin/matrixone/pkg/sql/physical"
	plan2 "github.com/matrixorigin/matrixone/pkg/sql/plan"
	"github.com/matrixorigin/matrixone/pkg/vm"
	"github.com/matrixorigin/matrixone/pkg/vm/engine"
)

type joinReviewOwner struct {
	Worker string
	Lanes  int
}

type joinReviewInput struct {
	NodeID           int32
	Rows             physical.Quantity
	DenseRowBytes    physical.Quantity
	DeclaredRowBytes physical.Quantity
	Owners           []joinReviewOwner
}

type joinReviewCandidate struct {
	Name                  string
	DenseTraffic          physical.TrafficEstimate
	DeclaredTraffic       physical.TrafficEstimate
	BuildResidentPerOwner physical.Quantity
	RiskResidentPerOwner  physical.Quantity
	BuildsPerOwner        int
	UniformBuildPartition bool
}

type joinBoundaryReview struct {
	NodeID                int32
	SkipReason            string
	Probe, Build          joinReviewInput
	TargetOwners          []string
	Dop                   int
	BuildCollector        string
	CapacityScenarioRows  physical.Quantity
	LocalQueryRemaining   physical.Quantity
	RuntimeFilterBuilds   int
	ShuffleRuntimeFilters int
	RangeKeys             []joinRangeKeyReview
	EquivalentKeys        equivalentShuffleReview
	Candidates            []joinReviewCandidate
	Decision              physical.AlternativeDecision
}

// reviewJoinBoundary is the read-only compiler adapter used by the private
// physical-plan inventory. Call before lowering the join, after child scopes
// and projected types are available. It does not change the existing plan or
// claim a globally legal alternative until its consumers have been replanned.
func (c *Compile) reviewJoinBoundary(node, left, right *plan.Node, probeScopes, buildScopes []*Scope) (joinBoundaryReview, error) {
	r, workers, local := c.collectJoinBoundary(node, left, right, probeScopes, buildScopes)
	if r.SkipReason != "" {
		return r, nil
	}
	topology := physical.Topology{Workers: make(map[string]physical.WorkerResources), Groups: make(map[string]physical.CapacityGroup)}
	for _, w := range workers {
		group := "cpu:" + w.Id
		topology.Groups[group] = physical.CapacityGroup{Unit: physical.CoreSeconds, Rate: physical.Known(float64(w.Mcpu))}
		topology.Workers[w.Id] = physical.WorkerResources{CPU: []string{group}}
	}
	return reviewJoinCandidates(c.proc.Ctx, topology, r, local)
}

func (c *Compile) collectJoinBoundary(node, left, right *plan.Node, probeScopes, buildScopes []*Scope) (joinBoundaryReview, engine.Nodes, string) {
	if node == nil || left == nil || right == nil || c.proc == nil {
		return joinBoundaryReview{SkipReason: "missing-join-input"}, nil, ""
	}
	r := joinBoundaryReview{NodeID: node.NodeId}
	if c.isPrepare || c.IsTpQuery() || len(c.cnList) < 2 {
		r.SkipReason = "not-multi-cn-ap"
		return r, nil, ""
	}
	h := node.GetStats().GetHashmapStats()
	if node.JoinType != plan.Node_INNER || node.IsRightJoin || h == nil || !h.Shuffle ||
		h.ShuffleMethod != plan.ShuffleMethod_Normal || h.ShuffleTypeForMultiCN != plan.ShuffleTypeForMultiCN_Simple || node.Stats.Dop <= 0 {
		r.SkipReason = "not-normal-simple-inner-shuffle"
		return r, nil, ""
	}
	// IsEquiJoin2 may orient an equality in place. The review must never
	// change the live predicate list merely to ask if the broadcast can hash.
	joinCopy := *node
	joinCopy.OnList = plan2.DeepCopyExprList(node.OnList)
	if !c.broadcastJoinUsesHash(&joinCopy) || hasODKUParentLookup(node) ||
		containsStatementInvariantDiagnosticInList(c.proc, node.OnList) ||
		c.joinNeedsLocalWindow(node, probeScopes, buildScopes) ||
		scopesContainOperator(probeScopes, vm.MergeRecursive) || scopesContainOperator(buildScopes, vm.MergeRecursive) {
		r.SkipReason = "not-ordinary-hash-inputs"
		return r, nil, ""
	}
	if _, pinned := sinkScanDependencyNode(probeScopes, buildScopes); pinned {
		r.SkipReason = "pinned-input"
		return r, nil, ""
	}
	// Same workers as the query-worker stage decision; do not record another
	// scheduler decision or infer a host/network topology from addresses.
	workers := c.materializeScheduledWorkers(c.scheduledQueryWorkers())
	local := toEngineNode(c.currentCNWorker())
	probe, probeOK := reviewScopeOwners(probeScopes, workers)
	build, buildOK := reviewScopeOwners(buildScopes, workers)
	if !probeOK || !buildOK || len(probe) < 2 || local.Id == "" {
		r.SkipReason = "unproved-source-owners"
		return r, nil, ""
	}
	ownerIDs := make([]string, 0, len(workers))
	seen := make(map[string]struct{}, len(workers))
	for _, w := range workers {
		if w.Id == "" || w.Mcpu <= 0 {
			r.SkipReason = "unproved-worker-capacity"
			return r, nil, ""
		}
		if _, exists := seen[w.Id]; exists {
			r.SkipReason = "duplicate-worker-identity"
			return r, nil, ""
		}
		ownerIDs = append(ownerIDs, w.Id)
		seen[w.Id] = struct{}{}
	}
	if _, ok := seen[local.Id]; !ok {
		r.SkipReason = "coordinator-outside-selected-workers"
		return r, nil, ""
	}
	r.Probe, r.Build = reviewProjectedInput(left, probe), reviewProjectedInput(right, build)
	r.TargetOwners, r.Dop = ownerIDs, int(node.Stats.Dop)
	r.RangeKeys = reviewJoinRangeKeys(c.pn.GetQuery(), node, left, right, probeScopes, buildScopes, workers)
	r.BuildCollector = local.Id
	if c.IsSingleScope(buildScopes) {
		r.BuildCollector = build[0].Worker
	}
	r.RuntimeFilterBuilds = len(node.RuntimeFilterBuildList)
	for _, spec := range node.RuntimeFilterBuildList {
		if spec != nil && spec.Expr == nil && spec.BuildExpr == nil {
			r.ShuffleRuntimeFilters++
		}
	}
	// Read the existing generation only. Cap-Used is the query remainder,
	// not the smaller query+CN AvailableMemory or a remote memory grant.
	if snapshot := c.proc.ExecutionResourceSnapshot(); snapshot.ID != 0 && !snapshot.Closed && snapshot.Cap >= snapshot.Used {
		r.LocalQueryRemaining = physical.Known(float64(snapshot.Cap - snapshot.Used))
	}
	r.CapacityScenarioRows = r.Build.Rows
	if bound, ok := plan2.ResidualInequalityBuildCapacityBound(c.pn.GetQuery(), right.NodeId); ok &&
		r.Build.Rows.Known && finiteReviewValue(bound) {
		r.CapacityScenarioRows = physical.Known(max(r.Build.Rows.Value, bound))
	}
	r.EquivalentKeys = reviewEquivalentShuffleKeys(c.pn.GetQuery(), node, r)
	return r, workers, local.Id
}

// Decide on complete inputs, before inserting a gather, allocating receivers
// or changing the join's shuffle metadata. A local-only subtree constrains its
// own execution. It need not constrain the delivery of its completed batches.
type physicalJoinChoice struct {
	node         *plan.Node
	gather       bool
	localShuffle engine.Nodes
}

func (c *Compile) selectPhysicalJoin(node, left, right *plan.Node, probe, build []*Scope) physicalJoinChoice {
	if hasODKUParentLookup(node) || containsStatementInvariantDiagnosticInList(c.proc, node.OnList) {
		return physicalJoinChoice{node: node, gather: true}
	}
	if c.joinNeedsLocalWindow(node, probe, build) {
		if owner, ok := c.coordinatorWindowShuffle(node, probe, build); ok {
			return physicalJoinChoice{node: node, localShuffle: engine.Nodes{owner}}
		}
		return physicalJoinChoice{node: node, gather: !c.preferCoordinatorBuildDelivery(node, left, right, probe, build)}
	}
	if node.Stats.HashmapStats.Shuffle {
		node = c.selectRangeShuffleKey(node, left, right, probe, build)
	}
	return physicalJoinChoice{node: node}
}

func (c *Compile) selectRangeShuffleKey(node, left, right *plan.Node, probeScopes, buildScopes []*Scope) *plan.Node {
	if c.execType != plan2.ExecTypeAP_MULTICN || len(c.cnList) < 2 || c.isPrepare || c.proc == nil ||
		len(node.OnList) < 2 || node.GetStats().GetHashmapStats().GetShuffleType() != plan.ShuffleType_Range ||
		equivalentShuffleLegality(c.pn.GetQuery(), node) != "" {
		return node
	}
	r, _, _ := c.collectJoinBoundary(node, left, right, probeScopes, buildScopes)
	if r.SkipReason != "" || len(r.EquivalentKeys.Keys) < 2 {
		return node
	}
	cap, err := c.proc.ExecutionQueryCapHint()
	if err != nil || cap == 0 {
		return node
	}
	localCap := float64(cap)
	if r.LocalQueryRemaining.Known {
		localCap = min(localCap, r.LocalQueryRemaining.Value)
	}
	selected := physical.SelectEquivalentRangeKey(r.EquivalentKeys.Keys, physical.Known(localCap))
	return applyEquivalentShuffleKey(c.pn.GetQuery(), node, r, selected)
}

// A coordinator-only producer need not pin its consumers. Existing broadcast
// lowering can attach the producer to the colocated probe and dispatch only
// its output batches. Each probe owner then constructs its own JoinMap.
func (c *Compile) preferCoordinatorBuildDelivery(node, left, right *plan.Node, probe, build []*Scope) bool {
	if c.execType != plan2.ExecTypeAP_MULTICN || c.isPrepare || c.proc == nil ||
		c.pn.GetQuery() == nil || c.pn.GetQuery().StmtType != plan.Query_SELECT ||
		node.IsRightJoin || (node.JoinType != plan.Node_INNER && node.JoinType != plan.Node_SEMI) ||
		node.Stats.HashmapStats.Shuffle || len(node.RuntimeFilterBuildList) != 0 || len(node.RuntimeFilterProbeList) != 0 ||
		len(probe) < 2 || !c.scopesRunOnCoordinator(build) || scopesContainOperator(probe, vm.Window) ||
		scopesContainOperator(probe, vm.MergeRecursive) || scopesContainOperator(build, vm.MergeRecursive) {
		return false
	}
	if _, pinned := sinkScanDependencyNode(probe, build); pinned {
		return false
	}
	// Do not replicate expression evaluation or change the ownership of
	// shared builds. IsEquiJoinCondition can reorient its arguments.
	if len(node.OnList) == 0 {
		return false
	}
	for _, expr := range node.OnList {
		args := expr.GetF().GetArgs()
		if len(args) != 2 || args[0].GetCol() == nil || args[1].GetCol() == nil ||
			!plan2.IsEquiJoinCondition(plan2.DeepCopyExpr(expr)) {
			return false
		}
	}
	workers := c.materializeScheduledWorkers(c.scheduledQueryWorkers())
	owners, ok := reviewScopeOwners(probe, workers)
	if !ok || len(owners) != len(probe) {
		return false
	}
	local := c.currentCNWorker().ID
	source, ok := reviewScopeOwners(build, workers)
	if !ok || source[0].Worker != local {
		return false
	}
	// Match the actual attachment order in compileBuildSideForBroadcastJoin.
	attached := false
	for _, s := range probe {
		if sameExecutionNode(s.NodeInfo, build[0].NodeInfo) {
			attached = sameExecutionAddr(s.NodeInfo.Addr, c.addr)
			break
		}
	}
	if !attached {
		return false
	}
	cap := c.localQueryRemaining()
	if cap == 0 {
		return false
	}
	p, b := reviewProjectedInput(left, owners), reviewProjectedInput(right, source)
	return physical.PreferBuildDelivery(reviewPayload(p.Rows, p.DenseRowBytes),
		reviewPayload(b.Rows, b.DeclaredRowBytes), reviewBuildResident(b.Rows, b.DeclaredRowBytes, 1, 1),
		physical.Known(float64(cap)), len(owners))
}

// A local rejection bound, never a reservation or a memory grant on a peer.
func (c *Compile) localQueryRemaining() uint64 {
	if c.proc == nil {
		return 0
	}
	limit, err := c.proc.ExecutionQueryCapHint()
	if err != nil {
		return 0
	}
	if s := c.proc.ExecutionResourceSnapshot(); s.ID != 0 {
		if s.Closed || s.Used >= s.Cap {
			return 0
		}
		limit = min(limit, s.Cap-s.Used)
	}
	return limit
}

func reviewScopeOwners(scopes []*Scope, workers engine.Nodes) ([]joinReviewOwner, bool) {
	lanes := make(map[string]int, len(workers))
	for _, s := range scopes {
		if s == nil || s.NodeInfo.Mcpu <= 0 || s.RootOp == nil || s.IsEnd {
			return nil, false
		}
		owner := ""
		for _, w := range workers {
			if sameExecutionNode(w, s.NodeInfo) {
				if owner != "" || w.Id == "" {
					return nil, false
				}
				owner = w.Id
			}
		}
		if owner == "" || lanes[owner] > math.MaxInt-s.NodeInfo.Mcpu {
			return nil, false
		}
		lanes[owner] += s.NodeInfo.Mcpu
	}
	result := make([]joinReviewOwner, 0, len(lanes))
	for _, w := range workers {
		if n := lanes[w.Id]; n > 0 {
			result = append(result, joinReviewOwner{Worker: w.Id, Lanes: n})
			delete(lanes, w.Id)
		}
	}
	return result, len(result) > 0 && len(lanes) == 0
}

func reviewProjectedInput(node *plan.Node, owners []joinReviewOwner) joinReviewInput {
	r := joinReviewInput{NodeID: node.NodeId, Owners: owners}
	if node.Stats != nil && !plan2.IsDefaultStats(node.Stats) && finiteReviewValue(node.Stats.Outcnt) {
		r.Rows = physical.Known(node.Stats.Outcnt)
	}
	rowTypes := make([]plan.Type, len(node.ProjectList))
	for i, expr := range node.ProjectList {
		if expr == nil {
			return r
		}
		rowTypes[i] = expr.Typ
	}
	declared, ok := plan2.MaterializedDeclaredRowSize(rowTypes)
	if !ok {
		return r
	}
	dense := float64(0)
	for _, typ := range rowTypes {
		t, err := types.TypeFromPlan(typ)
		if err != nil || t.TypeSize() <= 0 {
			return r
		}
		dense += float64(t.TypeSize())
	}
	if finiteReviewValue(dense) && dense > 0 {
		r.DenseRowBytes = physical.Known(dense)
		r.DeclaredRowBytes = physical.Known(declared)
	}
	return r
}

func finiteReviewValue(v float64) bool {
	return v >= 0 && !math.IsNaN(v) && !math.IsInf(v, 0)
}

func reviewPayload(rows, width physical.Quantity) physical.Quantity {
	if rows.Known && rows.Value == 0 {
		return physical.Known(0)
	}
	if !rows.Known || !width.Known || !finiteReviewValue(rows.Value*width.Value) {
		return physical.Quantity{}
	}
	return physical.Known(rows.Value * width.Value)
}

func reviewOwnerIDs(owners []joinReviewOwner) []string {
	ids := make([]string, len(owners))
	for i, owner := range owners {
		ids[i] = owner.Worker
	}
	return ids
}

func reviewInputVolume(input joinReviewInput, width physical.Quantity) physical.InputVolume {
	return physical.InputVolume{Owners: reviewOwnerIDs(input.Owners), Bytes: reviewPayload(input.Rows, width)}
}

// Keep actual owner fractions unknown. A sole source or an estimated zero
// has a determinate conditional payload without a distribution assumption.
func reviewSourcePayload(volume physical.InputVolume) []physical.OwnerPayload {
	result := make([]physical.OwnerPayload, len(volume.Owners))
	for i, owner := range volume.Owners {
		result[i].Worker = owner
		if len(volume.Owners) == 1 || (volume.Bytes.Known && volume.Bytes.Value == 0) {
			result[i].Bytes = volume.Bytes
		}
	}
	return result
}

// Resident components under a row/bucket scenario: declared rows plus the
// runtime's worst-key-width hash-cell projection. No claim of a full peak
// bound (e.g. row-estimation error, selection arrays and other stages).
func reviewBuildResident(rows, width physical.Quantity, totalBuckets, ownedBuckets int) physical.Quantity {
	if !rows.Known || !width.Known || totalBuckets <= 0 || ownedBuckets <= 0 || ownedBuckets > totalBuckets {
		return physical.Quantity{}
	}
	perBucket := math.Ceil(rows.Value / float64(totalBuckets))
	if perBucket == 0 {
		return physical.Known(0)
	}
	if !finiteReviewValue(perBucket) || perBucket >= float64(math.MaxUint64) {
		return physical.Quantity{}
	}
	cells := hashtable.EstimateStringHashMapSize(uint64(perBucket))
	resident := (perBucket*width.Value + float64(cells)) * float64(ownedBuckets)
	if cells == math.MaxUint64 || !finiteReviewValue(resident) || resident >= float64(math.MaxUint64) {
		return physical.Quantity{}
	}
	return physical.Known(resident)
}

func reviewJoinCandidates(ctx context.Context, topology physical.Topology, r joinBoundaryReview, collector string) (joinBoundaryReview, error) {
	probeDense, buildDense := reviewInputVolume(r.Probe, r.Probe.DenseRowBytes), reviewInputVolume(r.Build, r.Build.DenseRowBytes)
	probeDeclared, buildDeclared := reviewInputVolume(r.Probe, r.Probe.DeclaredRowBytes), reviewInputVolume(r.Build, r.Build.DeclaredRowBytes)
	if r.Dop <= 0 || len(r.TargetOwners) == 0 || r.Dop > math.MaxInt/len(r.TargetOwners) {
		r.SkipReason = "invalid-bucket-count"
		return r, nil
	}
	buckets := r.Dop * len(r.TargetOwners)
	choices := []struct {
		name         string
		choice       physical.JoinExchange
		total, owned int
	}{
		{"shuffle", physical.JoinExchange{Kind: physical.RepartitionJoin, Owners: r.TargetOwners}, buckets, r.Dop},
		{"broadcast", physical.JoinExchange{Kind: physical.BroadcastJoin, Owners: probeDense.Owners, BuildCollector: r.BuildCollector}, 1, 1},
		{"gather", physical.JoinExchange{Kind: physical.GatherJoin, Owners: []string{collector}}, 1, 1},
	}
	for _, x := range choices {
		dense, err := physical.EstimateJoinTraffic(ctx, topology, probeDense, buildDense, x.choice)
		if err != nil {
			return r, err
		}
		declared, err := physical.EstimateJoinTraffic(ctx, topology, probeDeclared, buildDeclared, x.choice)
		if err != nil {
			return r, err
		}
		r.Candidates = append(r.Candidates, joinReviewCandidate{Name: x.name, DenseTraffic: dense, DeclaredTraffic: declared,
			BuildResidentPerOwner: reviewBuildResident(r.Build.Rows, r.Build.DeclaredRowBytes, x.total, x.owned),
			RiskResidentPerOwner:  reviewBuildResident(r.CapacityScenarioRows, r.Build.DeclaredRowBytes, x.total, x.owned),
			BuildsPerOwner:        x.owned, UniformBuildPartition: x.total > 1})
	}
	// The ordinary shuffle is the reference. Real input scopes alone cannot
	// certify that the changed output distribution and runtime filters satisfy
	// the rest of the DAG, nor provide CPU, route rates or peak memory.
	region := physical.Region{ID: 0}
	for _, owner := range r.TargetOwners {
		region.Workers = append(region.Workers, physical.WorkerWork{Worker: owner})
	}
	actualDistribution, err := physical.EstimateJoinExchange(ctx, topology, reviewSourcePayload(probeDense), reviewSourcePayload(buildDense), choices[0].choice)
	if err != nil {
		return r, err
	}
	region.Exchanges = append(actualDistribution.Probe.Remote, actualDistribution.Build.Remote...)
	ref := physical.Alternative{Name: "shuffle", Legal: true, Regions: []physical.Region{region}}
	alternatives := []physical.Alternative{ref}
	for _, candidate := range r.Candidates[1:] {
		alternatives = append(alternatives, physical.Alternative{Name: candidate.Name,
			LegalReason: "requires downstream distribution and runtime-filter revalidation"})
	}
	decision, err := physical.ReviewAlternatives(ctx, topology, alternatives)
	r.Decision = decision
	return r, err
}
