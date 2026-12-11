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
	"math"
	"slices"

	"github.com/matrixorigin/matrixone/pkg/container/types"
	"github.com/matrixorigin/matrixone/pkg/pb/plan"
	"github.com/matrixorigin/matrixone/pkg/sql/physical"
	plan2 "github.com/matrixorigin/matrixone/pkg/sql/plan"
	routing "github.com/matrixorigin/matrixone/pkg/vm/engine/shuffle"
)

type rangeKeySideCost struct {
	UsesRangeScenario bool
	physical.RangeRoutingScenario
}

type equivalentKeyCost struct {
	Condition                   int
	Probe, Build                rangeKeySideCost
	DenseRemote, DeclaredRemote physical.Quantity
	RiskResidentPerOwner        physical.Quantity
	AllRowsSingleBucket         physical.Quantity
}

// Selected is only an experiment proposal based on conditional work. It is
// deliberately separate from AlternativeDecision's strict production gate.
type equivalentShuffleReview struct {
	Reference, Selected int
	Reason              string
	Keys                []equivalentKeyCost
}

func reviewEquivalentShuffleKeys(q *plan.Query, node *plan.Node, r joinBoundaryReview) equivalentShuffleReview {
	h := node.GetStats().GetHashmapStats()
	result := equivalentShuffleReview{Reference: -1, Selected: -1, Reason: "not-equivalent-range-keys"}
	if h == nil || h.ShuffleType != plan.ShuffleType_Range || len(r.RangeKeys) < 2 {
		return result
	}
	result.Reference, result.Selected = int(h.ShuffleColIdx), int(h.ShuffleColIdx)
	if reason := equivalentShuffleLegality(q, node); reason != "" {
		result.Reason = reason
		return result
	}
	owners, lanes := len(r.TargetOwners), r.Dop
	if owners < 2 || lanes <= 0 || lanes > math.MaxInt32/owners {
		result.Reason = "invalid-owners-or-lanes"
		return result
	}
	var reference equivalentKeyCost
	for _, key := range r.RangeKeys {
		if !key.Selected {
			continue
		}
		var ok bool
		reference, ok = costEquivalentKey(node.Stats, key, r)
		if !ok || !reference.DenseRemote.Known || !reference.DeclaredRemote.Known {
			result.Reason = "reference-cost-unknown"
			return result
		}
		result.Keys = append(result.Keys, reference)
		break
	}
	if len(result.Keys) == 0 {
		result.Reason = "reference-key-unknown"
		return result
	}
	best := reference
	result.Reason = "no-dominating-range-key-scenario"
	for _, key := range r.RangeKeys {
		if key.Selected || !key.Probe.Known || !key.NDV.Known || key.NDV.Value < plan2.ShuffleThreshHoldOfNDV {
			continue
		}
		candidate := equivalentRangeKeyNode(q, node, key)
		if candidate == nil {
			continue
		}
		work, ok := costEquivalentKey(candidate.Stats, key, r)
		if !ok {
			continue
		}
		result.Keys = append(result.Keys, work)
		if work.Probe.UsesRangeScenario && work.DenseRemote.Known && work.DeclaredRemote.Known &&
			work.RiskResidentPerOwner.Known && work.AllRowsSingleBucket.Known &&
			work.Probe.PeakBucketFraction < 1 && work.Build.PeakBucketFraction < 1 &&
			work.DenseRemote.Value < best.DenseRemote.Value && work.DeclaredRemote.Value < best.DeclaredRemote.Value {
			best = work
			result.Selected = key.Condition
			result.Reason = "conditional-transfer-savings"
		}
	}
	return result
}

// Existing consumers of a reused shuffle layout have already planned its
// key. Until general property propagation can replan them, do not alter it.
func equivalentShuffleLegality(q *plan.Query, node *plan.Node) string {
	h := node.GetStats().GetHashmapStats()
	if q == nil || h == nil || !h.Shuffle || h.ShuffleMethod != plan.ShuffleMethod_Normal ||
		h.ShuffleTypeForMultiCN != plan.ShuffleTypeForMultiCN_Simple || node.JoinType != plan.Node_INNER ||
		node.IsRightJoin || node.Limit != nil || node.Offset != nil || len(node.OrderBy) != 0 {
		return "not-ordinary-inner-range-shuffle"
	}
	if len(node.RuntimeFilterBuildList) != 1 || len(node.RuntimeFilterProbeList) != 1 {
		return "unproved-shuffle-ready-dependency"
	}
	a, b := node.RuntimeFilterBuildList[0], node.RuntimeFilterProbeList[0]
	if a == nil || b == nil || a.Tag != b.Tag || a.Expr != nil || b.Expr != nil || a.BuildExpr != nil || b.BuildExpr != nil {
		return "not-key-independent-shuffle-ready-dependency"
	}
	for _, parent := range q.Nodes {
		if parent == nil || !slices.Contains(parent.Children, node.NodeId) {
			continue
		}
		p := parent.GetStats().GetHashmapStats()
		if p != nil && p.Shuffle && p.ShuffleMethod == plan.ShuffleMethod_Reuse {
			return "consumer-reuses-reference-layout"
		}
	}
	return ""
}

// Construct only the candidate routing metadata, preserving all join
// predicates and logical statistics. The scan's range metadata already uses
// the same representation consumed by constructShuffleOperatorForJoin.
func equivalentRangeKeyNode(q *plan.Query, node *plan.Node, key joinRangeKeyReview) *plan.Node {
	id := key.Probe.ScanNode
	if q == nil || node == nil || node.GetStats().GetHashmapStats() == nil || !key.NDV.Known ||
		!key.Probe.Known || id < 0 || int(id) >= len(q.Nodes) || key.Condition < 0 || key.Condition >= len(node.OnList) {
		return nil
	}
	scan := q.Nodes[id].GetStats().GetHashmapStats()
	if scan == nil || scan.ShuffleType != plan.ShuffleType_Range || scan.ShuffleColIdx != key.Type {
		return nil
	}
	copyNode, stats, h := *node, *node.Stats, *node.Stats.HashmapStats
	h.ShuffleColIdx, h.ShuffleColMin, h.ShuffleColMax = int32(key.Condition), scan.ShuffleColMin, scan.ShuffleColMax
	h.Ranges, h.Nullcnt, h.StringRanges = scan.Ranges, scan.Nullcnt, nil
	stats.HashmapStats, copyNode.Stats = &h, &stats
	if !plan2.ShuffleJoinCandidateSurvivesRecheck(&copyNode, key.NDV.Value) {
		return nil
	}
	return &copyNode
}

// applyEquivalentShuffleTrial is the executable private consumer. A logical
// plan can be compiled again with different workers: never change its original
// shuffle annotations or predicate orientation in place.
func applyEquivalentShuffleTrial(q *plan.Query, node *plan.Node, r joinBoundaryReview) *plan.Node {
	d := r.EquivalentKeys
	if r.SkipReason != "" || d.Reference == d.Selected || d.Selected < 0 || equivalentShuffleLegality(q, node) != "" ||
		int(node.Stats.HashmapStats.ShuffleColIdx) != d.Reference {
		return node
	}
	for _, key := range r.RangeKeys {
		if key.Condition != d.Selected {
			continue
		}
		candidate := equivalentRangeKeyNode(q, node, key)
		if candidate == nil {
			return node
		}
		candidate.OnList = plan2.DeepCopyExprList(node.OnList)
		if !plan2.IsEquiJoinCondition(candidate.OnList[key.Condition]) {
			return node
		}
		return candidate
	}
	return node
}

func costEquivalentKey(stats *plan.Stats, key joinRangeKeyReview, r joinBoundaryReview) (equivalentKeyCost, bool) {
	owners, lanes := len(r.TargetOwners), r.Dop
	buckets := owners * lanes
	h := stats.GetHashmapStats()
	signed, unsigned := routing.RangeBoundaries(types.T(key.Type), stats, buckets)
	target, ok := integralKeyLayout(key.Type, h.ShuffleColMin, h.ShuffleColMax, buckets, signed, unsigned)
	if !ok {
		return equivalentKeyCost{}, false
	}
	work := equivalentKeyCost{Condition: key.Condition,
		Probe: rangeKeySide(key.Probe, target, r.TargetOwners, lanes),
		Build: rangeKeySide(key.Build, target, r.TargetOwners, lanes)}
	work.DenseRemote = equivalentRemotePayload(r.Probe, r.Build, work, false)
	work.DeclaredRemote = equivalentRemotePayload(r.Probe, r.Build, work, true)
	if r.CapacityScenarioRows.Known {
		// Scenario component projection: charge each lane as if it held the
		// busiest bucket. It is not a bound on a real skewed build or on peak
		// query memory. Also expose the key-independent one-bucket risk case.
		rows := r.CapacityScenarioRows.Value * work.Build.PeakBucketFraction * float64(lanes)
		if finiteReviewValue(rows) {
			work.RiskResidentPerOwner = reviewBuildResident(physical.Known(rows), r.Build.DeclaredRowBytes, lanes, lanes)
		}
		work.AllRowsSingleBucket = reviewBuildResident(r.CapacityScenarioRows, r.Build.DeclaredRowBytes, 1, 1)
	}
	return work, true
}

func equivalentRemotePayload(probe, build joinReviewInput, work equivalentKeyCost, declared bool) physical.Quantity {
	pw, bw := probe.DenseRowBytes, build.DenseRowBytes
	if declared {
		pw, bw = probe.DeclaredRowBytes, build.DeclaredRowBytes
	}
	a, b := reviewPayload(probe.Rows, pw), reviewPayload(build.Rows, bw)
	if !a.Known || !b.Known {
		return physical.Quantity{}
	}
	v := a.Value*work.Probe.RemoteFraction + b.Value*work.Build.RemoteFraction
	if !finiteReviewValue(v) {
		return physical.Quantity{}
	}
	return physical.Known(v)
}

func rangeKeySide(source scanRangeAffinity, target physical.IntegralRangeLayout, owners []string, lanes int) rangeKeySideCost {
	// Explicit unknown-distribution comparison scenario, not a proof.
	result := rangeKeySideCost{RangeRoutingScenario: physical.RangeRoutingScenario{
		RemoteFraction: 1 - 1/float64(len(owners)), PeakBucketFraction: 1 / float64(len(owners)*lanes), PeakOwnerFraction: 1 / float64(len(owners)),
	}}
	if !source.Known || source.Nulls != 0 || !slices.Equal(source.Owners, owners) {
		return result
	}
	layout, ok := integralKeyLayout(source.Type, source.Min, source.Max, len(owners), source.SignedCuts, source.UnsignedCuts)
	if !ok {
		return result
	}
	if scenario, valid := physical.EstimateRangeRouting(layout, target, lanes); valid {
		result.UsesRangeScenario, result.RangeRoutingScenario = true, scenario
	}
	return result
}

func integralKeyLayout(typ int32, minKey, maxKey int64, buckets int, signed []int64, unsigned []uint64) (physical.IntegralRangeLayout, bool) {
	t := types.T(typ)
	if t.IsSignedInt() {
		if len(unsigned) > 0 {
			return physical.IntegralRangeLayout{}, false
		}
		ordered := func(v int64) uint64 { return uint64(v) ^ (uint64(1) << 63) }
		cuts := make([]uint64, len(signed))
		for i, v := range signed {
			cuts[i] = ordered(v)
		}
		return physical.IntegralRangeCuts(ordered(minKey), ordered(maxKey), buckets, cuts)
	}
	if t.IsUnsignedInt() && len(signed) == 0 {
		return physical.IntegralRangeCuts(uint64(minKey), uint64(maxKey), buckets, unsigned)
	}
	return physical.IntegralRangeLayout{}, false
}
