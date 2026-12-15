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
	"slices"

	"github.com/gogo/protobuf/proto"
	"github.com/matrixorigin/matrixone/pkg/container/types"
	"github.com/matrixorigin/matrixone/pkg/objectio"
	"github.com/matrixorigin/matrixone/pkg/pb/plan"
	"github.com/matrixorigin/matrixone/pkg/sql/colexec/dispatch"
	"github.com/matrixorigin/matrixone/pkg/sql/colexec/group"
	"github.com/matrixorigin/matrixone/pkg/sql/colexec/shuffle"
	"github.com/matrixorigin/matrixone/pkg/sql/physical"
	plan2 "github.com/matrixorigin/matrixone/pkg/sql/plan"
	"github.com/matrixorigin/matrixone/pkg/vm/engine"
)

type distinctPlacement struct {
	worker engine.Node
	keys   []int32
	owners int
}

// Keep the input gathers intact. A complete tuple is routed to one local
// owner only after the input streams reach the coordinator.
func (c *Compile) parallelUnionDistinct(node *plan.Node, preserveOwners bool, inputs ...[]*Scope) distinctPlacement {
	if node == nil || node.NodeType != plan.Node_UNION || node.Stats == nil ||
		c.IsTpQuery() || c.isPrepare || c.ncpu <= 1 || len(node.ProjectList) == 0 {
		return distinctPlacement{}
	}
	worker, ok := c.coordinatorQueryWorker()
	if !ok {
		return distinctPlacement{}
	}
	dop := min(c.capFanoutByMaxDop(c.ncpu), int(node.Stats.Dop))
	for _, scopes := range inputs {
		if len(scopes) == 0 {
			return distinctPlacement{}
		}
		for _, s := range scopes {
			if s == nil || s.Proc == nil || (node.SpillMem != 0 && !sameExecutionNode(s.NodeInfo, worker)) {
				return distinctPlacement{}
			}
		}
	}
	if node.SpillMem == 0 {
		if !preserveOwners || c.execType != plan2.ExecTypeAP_MULTICN || len(c.cnList) < 2 {
			return distinctPlacement{}
		}
		dop = c.distributedDistinctOwners(node, worker, dop, inputs)
	} else {
		if len(c.cnList) != 1 {
			return distinctPlacement{}
		}
		dop = min(dop, int(node.SpillMem/group.MinAutoSpillMem))
	}
	if dop <= 1 {
		return distinctPlacement{}
	}
	keys := completeUnionKeys(node)
	if len(keys) == 0 {
		return distinctPlacement{}
	}
	return distinctPlacement{worker: worker, keys: keys, owners: dop}
}

func (c *Compile) distributedDistinctOwners(node *plan.Node, worker engine.Node, dop int, inputs [][]*Scope) int {
	q := c.pn.GetQuery()
	if q == nil || q.StmtType != plan.Query_SELECT || queryMayProduceGroupingSentinels(q) ||
		worker.Id == "" || c.proc == nil {
		return 1
	}
	remote := false
	for _, scopes := range inputs {
		owners, ok := reviewScopeOwners(scopes, c.cnList)
		if !ok {
			return 1
		}
		for _, owner := range owners {
			remote = remote || owner.Worker != worker.Id
		}
	}
	if !remote {
		return 1
	}
	limit := c.localQueryRemaining()
	input := reviewProjectedInput(node, nil)
	payload := reviewPayload(input.Rows, input.DenseRowBytes)
	batch := reviewPayload(physical.Known(float64(objectio.BlockMaxRows)), input.DeclaredRowBytes)
	return physical.DistinctOwners(min(dop, worker.Mcpu, shuffle.MaxOwnedBuckets), payload, batch,
		uint64(group.AutoSpillMem()), uint64(group.MinAutoSpillMem), limit)
}

func completeUnionKeys(node *plan.Node) []int32 {
	if len(node.PhysicalEqualityKeyList) > 0 && len(node.PhysicalEqualityKeyList) != len(node.ProjectList) {
		return nil
	}
	keys := make([]int32, len(node.ProjectList))
	for i, expr := range node.ProjectList {
		if expr == nil || expr.GetCol() == nil || expr.GetCol().RelPos != 0 || expr.GetCol().ColPos != int32(i) {
			return nil
		}
		switch types.T(expr.Typ.Id) {
		case types.T_bool, types.T_int8, types.T_int16, types.T_int32, types.T_int64,
			types.T_uint8, types.T_uint16, types.T_uint32, types.T_uint64,
			types.T_decimal64, types.T_decimal128, types.T_date, types.T_datetime,
			types.T_timestamp, types.T_time:
		default:
			return nil
		}
		if len(node.PhysicalEqualityKeyList) > 0 {
			physical := node.PhysicalEqualityKeyList[i]
			if physical == nil || physical.GetCol() == nil ||
				physical.GetCol().RelPos != 0 || physical.GetCol().ColPos != int32(i) {
				return nil
			}
			visibleType, physicalType := expr.Typ, physical.Typ
			visibleType.NotNullable, physicalType.NotNullable = false, false
			if !proto.Equal(&visibleType, &physicalType) {
				return nil
			}
		}
		keys[i] = int32(i)
	}
	return keys
}

// Only a mergeable aggregate may consume the disjoint complete owners without
// gathering first. Each owner still deduplicates full UNION tuples, and the
// aggregate's ordinary MergeGroup completes keys shared by different owners.
func canPreserveParallelUnionDistinctOwners(aggregate, union *plan.Node) bool {
	return aggregate != nil && aggregate.NodeType == plan.Node_AGG && len(aggregate.GroupBy) > 0 &&
		union != nil && union.NodeType == plan.Node_UNION &&
		len(union.Children) == 2 && union.Limit == nil && union.Offset == nil &&
		len(union.OrderBy) == 0 && len(union.FilterList) == 0 && !union.FilterIsBarrier &&
		aggregate.ExtraOptions == "" && !slices.Contains(aggregate.GroupingFlag, false) &&
		!nodeHasUserLevelLockFunction(union) && !nodeHasUserLevelLockFunction(aggregate)
}

func (c *Compile) compileParallelUnionDistinctOwners(node *plan.Node, left, right []*Scope, p distinctPlacement) []*Scope {
	keys, dop := p.keys, p.owners
	owners := c.newScopeListWithNode(dop, 2, p.worker)
	feeders := []*Scope{c.newMergeScope(left), c.newMergeScope(right)}
	for i, source := range feeders {
		router := shuffle.NewArgument()
		router.ShuffleType = int32(plan.ShuffleType_Hash)
		router.ShuffleKeyColumns = append([]int32(nil), keys...)
		router.BucketNum = int32(dop)
		router.DrainAllBuckets = true
		if node.SpillMem == 0 {
			// The distributed placement caps its owners to the local exchange
			// limit. Account the two routers' output with the query as well.
			router.OwnedOutput = true
			router.OwnedColumnCount = len(node.ProjectList)
		}
		router.SetAnalyzeControl(c.anal.curNodeIdx, false)
		source.setRootOperator(router)
		send, err := constructLocalDispatchFromScopes(i, owners, source)
		if err != nil {
			panic(err) // placement and receiver shape were established above
		}
		send.FuncId = dispatch.ShuffleToAllFunc
		send.ShuffleType = plan2.ShuffleToRegIndex
		send.SetAnalyzeControl(c.anal.curNodeIdx, false)
		source.setRootOperator(send)
		source.IsEnd = true
	}
	owners[0].PreScopes = append(owners[0].PreScopes, feeders...)
	for _, owner := range owners {
		op := c.constructDistinctSetGroup(node)
		if node.SpillMem == 0 {
			op.LocalAutoSpillShares = dop
		} else {
			op.SpillMem = node.SpillMem / int64(dop)
		}
		op.SetAnalyzeControl(c.anal.curNodeIdx, c.anal.isFirst)
		owner.setRootOperator(op)
	}
	c.anal.isFirst = false
	return owners
}
