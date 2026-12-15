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
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"

	"github.com/matrixorigin/matrixone/pkg/container/hashtable"
	"github.com/matrixorigin/matrixone/pkg/container/types"
	mock_lock "github.com/matrixorigin/matrixone/pkg/frontend/test/mock_lock"
	"github.com/matrixorigin/matrixone/pkg/lockservice"
	"github.com/matrixorigin/matrixone/pkg/pb/plan"
	"github.com/matrixorigin/matrixone/pkg/sql/colexec"
	windowop "github.com/matrixorigin/matrixone/pkg/sql/colexec/window"
	"github.com/matrixorigin/matrixone/pkg/sql/physical"
	plan2 "github.com/matrixorigin/matrixone/pkg/sql/plan"
	"github.com/matrixorigin/matrixone/pkg/vm"
	"github.com/matrixorigin/matrixone/pkg/vm/engine"
)

func TestCoordinatorBuildDelivery(t *testing.T) {
	workers := engine.Nodes{{Id: "a", Addr: "local:6001", Mcpu: 4}, {Id: "b", Addr: "remote:6001", Mcpu: 4}}
	for _, tc := range []struct {
		name       string
		rows       float64
		wantProbes int
	}{
		{"small complete build", 20, 2},
		{"expensive copies", 80000, 1},
		{"unknown build", -1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCompileForShuffleJoinTest(t, workers)
			c.execType = plan2.ExecTypeAP_MULTICN
			lock := mock_lock.NewMockLockService(gomock.NewController(t))
			lock.EXPECT().GetConfig().Return(lockservice.Config{ServiceID: "a"}).AnyTimes()
			c.proc.Base.LockService = lock
			c.proc.Base.Lim.Size = 1 << 30
			node := newShuffleJoinTestNode(4)
			node.Stats.HashmapStats.Shuffle = false
			node.JoinType = plan.Node_SEMI
			left := &plan.Node{Stats: &plan.Stats{Outcnt: 100000}, ProjectList: []*plan.Expr{makeMarkJoinTestColumn(0, 0, true)}}
			right := &plan.Node{ProjectList: []*plan.Expr{makeMarkJoinTestColumn(1, 0, true)}}
			if tc.rows >= 0 {
				right.Stats = &plan.Stats{Outcnt: tc.rows}
			}
			c.pn = &plan.Plan{Plan: &plan.Plan_Query{Query: &plan.Query{StmtType: plan.Query_SELECT, Nodes: []*plan.Node{left, right, node}}}}
			// Remote comes first: attaching the source to probe[0] would encode Window remotely.
			probes := []*Scope{newShuffleJoinTestScope(t, workers[1], 4), newShuffleJoinTestScope(t, workers[0], 4)}
			build := newShuffleJoinTestScope(t, workers[0], 1)
			build.setRootOperator(windowop.NewArgument())
			choice := c.selectPhysicalJoin(node, left, right, probes, []*Scope{build})
			require.Equal(t, tc.wantProbes == 1, choice.gather)
			require.Empty(t, choice.localShuffle)
			require.False(t, build.IsEnd, "selection must not attach senders")
			result := c.compileJoin(node, left, right, probes, []*Scope{build})
			defer ReleaseScopes(result)
			require.Len(t, result, tc.wantProbes)
			for _, s := range result {
				require.Equal(t, s.NodeInfo.Addr == c.addr, scopesContainOperator([]*Scope{s}, vm.Window))
				require.True(t, scopesContainOperator([]*Scope{s}, vm.HashBuild))
			}
		})
	}
}

func TestReviewProjectedInputUsesMaterializedSlots(t *testing.T) {
	node := &plan.Node{NodeId: 10, Stats: &plan.Stats{Outcnt: 100, Rowsize: 10000},
		ProjectList: []*plan.Expr{
			{Typ: plan.Type{Id: int32(types.T_int64), NotNullable: true}},
			{Typ: plan.Type{Id: int32(types.T_varchar), Width: 20}},
		}}
	got := reviewProjectedInput(node, nil)
	require.Equal(t, physical.Known(100), got.Rows)
	require.Equal(t, physical.Known(8+types.VarlenaSize), got.DenseRowBytes)
	require.Equal(t, physical.Known(8+types.VarlenaSize+80+1), got.DeclaredRowBytes)
	// A missing/unsupported declaration cannot become a guessed exact width.
	node.ProjectList[1].Typ.Width = 0
	got = reviewProjectedInput(node, nil)
	require.False(t, got.DeclaredRowBytes.Known)
	require.False(t, got.DenseRowBytes.Known)
	node.Stats = plan2.DefaultStats()
	require.False(t, reviewProjectedInput(node, nil).Rows.Known)
}

func TestReviewScopeOwnersPreservesPhysicalIdentity(t *testing.T) {
	workers := engine.Nodes{{Id: "a", Addr: "a:1", Mcpu: 14}, {Id: "b", Addr: "b:1", Mcpu: 14}}
	scopes := []*Scope{
		{NodeInfo: engine.Node{Id: "b", Addr: "b:1", Mcpu: 1}, RootOp: colexec.NewMockOperator()},
		{NodeInfo: engine.Node{Id: "a", Addr: "a:1", Mcpu: 4}, RootOp: colexec.NewMockOperator()},
		{NodeInfo: engine.Node{Id: "b", Addr: "b:1", Mcpu: 3}, RootOp: colexec.NewMockOperator()},
	}
	owners, ok := reviewScopeOwners(scopes, workers)
	require.True(t, ok)
	require.Equal(t, []joinReviewOwner{{"a", 4}, {"b", 4}}, owners)
	// A scope with a nonselected owner never extends the scheduled set.
	scopes[0].NodeInfo = engine.Node{Id: "c", Addr: "c:1", Mcpu: 1}
	_, ok = reviewScopeOwners(scopes, workers)
	require.False(t, ok)
}

func TestReviewJoinCandidatesKeepsRiskAndExpectedWorkSeparate(t *testing.T) {
	owners := []joinReviewOwner{{"a", 1}, {"b", 14}}
	r := joinBoundaryReview{NodeID: 2, TargetOwners: []string{"a", "b"}, Dop: 2, BuildCollector: "a",
		Probe:                joinReviewInput{Rows: physical.Known(200), DenseRowBytes: physical.Known(10), DeclaredRowBytes: physical.Known(10), Owners: owners},
		Build:                joinReviewInput{Rows: physical.Known(20), DenseRowBytes: physical.Known(10), DeclaredRowBytes: physical.Known(100), Owners: owners},
		CapacityScenarioRows: physical.Known(100)}
	topology := physical.Topology{Workers: map[string]physical.WorkerResources{"a": {}, "b": {}}}
	got, err := reviewJoinCandidates(context.Background(), topology, r, "a")
	require.NoError(t, err)
	require.Len(t, got.Candidates, 3)
	sh, bc := got.Candidates[0], got.Candidates[1]
	// The source lane counts 1 and 14 do not imply a 1:14 row split.
	require.Equal(t, physical.Known(1100), sh.DenseTraffic.Uniform)
	require.Equal(t, physical.Known(0), sh.DenseTraffic.Minimum)
	require.Equal(t, physical.Known(2200), sh.DenseTraffic.Maximum)
	require.Equal(t, physical.Known(300), bc.DenseTraffic.Uniform)
	require.Equal(t, physical.Known(200), bc.DenseTraffic.Minimum)
	require.Equal(t, physical.Known(400), bc.DenseTraffic.Maximum)
	require.Equal(t, 2, sh.BuildsPerOwner)
	require.Equal(t, 1, bc.BuildsPerOwner)
	require.Equal(t, physical.Known(2*(500+float64(hashtable.EstimateStringHashMapSize(5)))), sh.BuildResidentPerOwner)
	require.Equal(t, physical.Known(2000+float64(hashtable.EstimateStringHashMapSize(20))), bc.BuildResidentPerOwner)
	require.Equal(t, physical.Known(10000+float64(hashtable.EstimateStringHashMapSize(100))), bc.RiskResidentPerOwner)
	require.Equal(t, "shuffle", got.Decision.Selected)
	require.Equal(t, physical.ReviewIllegal, got.Decision.Reviews[1].Reason)
	require.NotEmpty(t, got.Decision.Reviews[0].Bound.Unknown)
}

func TestReviewJoinBoundaryDoesNotMutateCompilerInputs(t *testing.T) {
	workers := engine.Nodes{{Id: "a", Addr: "a:1", Mcpu: 4}, {Id: "b", Addr: "b:1", Mcpu: 4}}
	c := newCompileForShuffleJoinTest(t, workers)
	c.execType = plan2.ExecTypeAP_MULTICN
	lock := mock_lock.NewMockLockService(gomock.NewController(t))
	lock.EXPECT().GetConfig().Return(lockservice.Config{ServiceID: "a"}).AnyTimes()
	c.proc.Base.LockService = lock
	left := &plan.Node{NodeId: 0, Stats: &plan.Stats{Outcnt: 200}, ProjectList: []*plan.Expr{{Typ: plan.Type{Id: int32(types.T_int64)}}}}
	right := &plan.Node{NodeId: 1, Stats: &plan.Stats{Outcnt: 20}, ProjectList: []*plan.Expr{{Typ: plan.Type{Id: int32(types.T_int64)}}}}
	node := newShuffleJoinTestNode(2)
	node.NodeId, node.Children = 2, []int32{0, 1}
	node.Stats.HashmapStats.ShuffleMethod = plan.ShuffleMethod_Normal
	args := node.OnList[0].GetF().Args
	args[0], args[1] = args[1], args[0] // The ordinary hash check reorients this.
	c.pn = &plan.Plan{Plan: &plan.Plan_Query{Query: &plan.Query{Nodes: []*plan.Node{left, right, node}}}}
	probe := []*Scope{{NodeInfo: workers[0], RootOp: colexec.NewMockOperator()}, {NodeInfo: workers[1], RootOp: colexec.NewMockOperator()}}
	build := []*Scope{{NodeInfo: workers[0], RootOp: colexec.NewMockOperator()}, {NodeInfo: workers[1], RootOp: colexec.NewMockOperator()}}
	before := c.proc.ExecutionResourceSnapshot()
	got, err := c.reviewJoinBoundary(node, left, right, probe, build)
	require.NoError(t, err)
	require.Empty(t, got.SkipReason)
	require.Equal(t, []string{"a", "b"}, got.TargetOwners)
	require.Equal(t, "a", got.BuildCollector)
	require.Equal(t, "shuffle", got.Decision.Selected)
	require.EqualValues(t, 1, node.OnList[0].GetF().Args[0].GetCol().RelPos)
	require.True(t, node.Stats.HashmapStats.Shuffle)
	require.Equal(t, before, c.proc.ExecutionResourceSnapshot())
}

func TestSelectPhysicalJoinUsesActualRangeOwners(t *testing.T) {
	workers := engine.Nodes{{Id: "a", Addr: "a:1", Mcpu: 4}, {Id: "b", Addr: "b:1", Mcpu: 4}}
	c := newCompileForShuffleJoinTest(t, workers)
	c.execType = plan2.ExecTypeAP_MULTICN
	lock := mock_lock.NewMockLockService(gomock.NewController(t))
	lock.EXPECT().GetConfig().Return(lockservice.Config{ServiceID: "a"}).AnyTimes()
	c.proc.Base.LockService = lock
	c.proc.Base.Lim.Size = 1 << 30
	typ := plan.Type{Id: int32(types.T_int64)}
	col := func(pos int32) *plan.Expr {
		return &plan.Expr{Typ: typ, Expr: &plan.Expr_Col{Col: &plan.ColRef{ColPos: pos}}}
	}
	scan := func(id int32, rows float64) *plan.Node {
		return &plan.Node{NodeId: id, NodeType: plan.Node_TABLE_SCAN,
			TableDef:    &plan.TableDef{Cols: []*plan.ColDef{{Name: "other", Typ: typ}, {Name: "key", Typ: typ}}, Pkey: &plan.PrimaryKeyDef{PkeyColName: "key", Names: []string{"key"}}},
			ProjectList: []*plan.Expr{col(0), col(1)},
			Stats: &plan.Stats{TableCnt: rows, Outcnt: rows, HashmapStats: &plan.HashMapStats{Shuffle: true, ShuffleType: plan.ShuffleType_Range,
				ShuffleColIdx: typ.Id, ShuffleColMin: 1, ShuffleColMax: 300001}},
		}
	}
	left, right := scan(0, 1000000), scan(1, 100000)
	node := newShuffleJoinTestNode(2)
	node.NodeId, node.Children = 2, []int32{0, 1}
	h := node.Stats.HashmapStats
	h.ShuffleType, h.ShuffleMethod, h.ShuffleColMin, h.ShuffleColMax = plan.ShuffleType_Range, plan.ShuffleMethod_Normal, 1, 1000000
	node.RuntimeFilterBuildList = []*plan.RuntimeFilterSpec{{Tag: 1}}
	node.RuntimeFilterProbeList = []*plan.RuntimeFilterSpec{{Tag: 1}}
	alt := plan2.DeepCopyExpr(node.OnList[0])
	alt.GetF().Args[0].GetCol().ColPos, alt.GetF().Args[1].GetCol().ColPos, alt.Ndv = 1, 1, 200000
	node.OnList = append(node.OnList, alt)
	c.pn = &plan.Plan{Plan: &plan.Plan_Query{Query: &plan.Query{Nodes: []*plan.Node{left, right, node}}}}
	scopes := func(scan *plan.Node) []*Scope {
		result := make([]*Scope, len(workers))
		for i, w := range workers {
			w.CNCNT, w.CNIDX = int32(len(workers)), int32(i)
			result[i] = &Scope{NodeInfo: w, RootOp: colexec.NewMockOperator(), DataSource: &Source{node: scan}}
		}
		return result
	}
	probe, build := scopes(left), scopes(right)
	before := c.proc.ExecutionResourceSnapshot()
	selectNode := func() *plan.Node { return c.selectPhysicalJoin(node, left, right, probe, build).node }
	selected := selectNode()
	require.NotSame(t, node, selected)
	require.EqualValues(t, 1, selected.Stats.HashmapStats.ShuffleColIdx)
	require.EqualValues(t, 0, h.ShuffleColIdx)
	require.Equal(t, before, c.proc.ExecutionResourceSnapshot())
	build[1].DataSource = nil
	require.Same(t, node, selectNode(), "unknown build affinity")
	build[1].DataSource = &Source{node: right}
	c.execType = plan2.ExecTypeAP_ONECN
	require.Same(t, node, selectNode(), "single-CN path")
}
