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
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/matrixorigin/matrixone/pkg/container/types"
	"github.com/matrixorigin/matrixone/pkg/pb/plan"
	"github.com/matrixorigin/matrixone/pkg/sql/physical"
	plan2 "github.com/matrixorigin/matrixone/pkg/sql/plan"
)

func TestReviewEquivalentShuffleKeysUsesCostAndPreservesLogicalPlan(t *testing.T) {
	typ := int32(types.T_int64)
	node := newShuffleJoinTestNode(2)
	node.NodeId = 2
	node.Children = []int32{0, 1}
	node.Stats.HashmapStats.ShuffleType = plan.ShuffleType_Range
	node.Stats.HashmapStats.ShuffleMethod = plan.ShuffleMethod_Normal
	node.Stats.HashmapStats.ShuffleColMin = 1
	node.Stats.HashmapStats.ShuffleColMax = 1000000
	node.RuntimeFilterBuildList = []*plan.RuntimeFilterSpec{{Tag: 1}}
	node.RuntimeFilterProbeList = []*plan.RuntimeFilterSpec{{Tag: 1}}
	alt := plan2.DeepCopyExpr(node.OnList[0])
	alt.GetF().Args[0].GetCol().ColPos, alt.GetF().Args[1].GetCol().ColPos = 1, 1
	node.OnList = append(node.OnList, alt)
	affinity := func(id int32, lo, hi int64) scanRangeAffinity {
		return scanRangeAffinity{Known: true, ScanNode: id, Type: typ, Owners: []string{"a", "b"}, Min: lo, Max: hi}
	}
	probe, build := affinity(0, 1, 300001), affinity(1, 2, 300002)
	scan := func(a scanRangeAffinity) *plan.Node {
		return &plan.Node{NodeId: a.ScanNode, Stats: &plan.Stats{HashmapStats: &plan.HashMapStats{Shuffle: true, ShuffleType: plan.ShuffleType_Range,
			ShuffleColIdx: a.Type, ShuffleColMin: a.Min, ShuffleColMax: a.Max}}}
	}
	parent := &plan.Node{NodeId: 3, Children: []int32{2}, Stats: &plan.Stats{HashmapStats: &plan.HashMapStats{}}}
	q := &plan.Query{Nodes: []*plan.Node{scan(probe), scan(build), node, parent}}
	input := func(rows float64) joinReviewInput {
		return joinReviewInput{Rows: physical.Known(rows), DenseRowBytes: physical.Known(16), DeclaredRowBytes: physical.Known(32)}
	}
	r := joinBoundaryReview{TargetOwners: []string{"a", "b"}, Dop: 2, Probe: input(1000000), Build: input(100000), CapacityScenarioRows: physical.Known(100000),
		RangeKeys: []joinRangeKeyReview{{Condition: 0, Selected: true, Type: typ, NDV: physical.Known(1000000)},
			{Condition: 1, Type: typ, NDV: physical.Known(200000), Probe: probe, Build: build}}}
	r.EquivalentKeys = reviewEquivalentShuffleKeys(q, node, r)
	require.Equal(t, 1, r.EquivalentKeys.Selected)
	require.Len(t, r.EquivalentKeys.Keys, 2)
	require.Less(t, r.EquivalentKeys.Keys[1].DenseRemote.Value, r.EquivalentKeys.Keys[0].DenseRemote.Value)
	require.Equal(t, 1, physical.SelectEquivalentRangeKey(r.EquivalentKeys.Keys, physical.Known(1<<30)))
	require.Equal(t, 0, physical.SelectEquivalentRangeKey(r.EquivalentKeys.Keys, physical.Quantity{}))
	require.Equal(t, 0, physical.SelectEquivalentRangeKey(r.EquivalentKeys.Keys, physical.Known(1)))
	selected := applyEquivalentShuffleTrial(q, node, r)
	require.NotSame(t, node, selected)
	require.EqualValues(t, 1, selected.Stats.HashmapStats.ShuffleColIdx)
	require.EqualValues(t, 0, node.Stats.HashmapStats.ShuffleColIdx)
	require.Equal(t, node.OnList, selected.OnList)
	require.Equal(t, node.RuntimeFilterBuildList, selected.RuntimeFilterBuildList)
	require.EqualValues(t, 1000000, node.Stats.HashmapStats.ShuffleColMax)
	// A downstream reuse consumer still requires the reference key.
	parent.Stats.HashmapStats.Shuffle = true
	parent.Stats.HashmapStats.ShuffleMethod = plan.ShuffleMethod_Reuse
	require.Equal(t, "consumer-reuses-reference-layout", reviewEquivalentShuffleKeys(q, node, r).Reason)
	require.Same(t, node, applyEquivalentShuffleTrial(q, node, r))
	parent.Stats.HashmapStats.Shuffle = false
	// If the build domain is wholly outside the candidate layout, all its
	// rows land in one bucket. Network savings alone cannot justify that.
	r.RangeKeys[1].Build = affinity(1, 100000000, 200000000)
	require.Equal(t, 0, reviewEquivalentShuffleKeys(q, node, r).Selected)
	// Unknown build affinity is an explicit uniform scenario, not zero bytes.
	r.RangeKeys[1].Build = scanRangeAffinity{}
	d := reviewEquivalentShuffleKeys(q, node, r)
	require.Equal(t, 1, d.Selected)
	require.Equal(t, 0, physical.SelectEquivalentRangeKey(d.Keys, physical.Known(1<<30)))
	require.False(t, d.Keys[1].Build.UsesRangeScenario)
	require.Equal(t, 0.5, d.Keys[1].Build.RemoteFraction)
}
