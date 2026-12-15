// Copyright 2026 Matrix Origin
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package compile

import (
	"github.com/matrixorigin/matrixone/pkg/pb/plan"
	plan2 "github.com/matrixorigin/matrixone/pkg/sql/plan"
	"github.com/matrixorigin/matrixone/pkg/vm"
	"github.com/matrixorigin/matrixone/pkg/vm/engine"
)

// Use the same force-one-CN decision before and during probe compilation:
// build placement must follow the final probe owner, not the original scans.
func broadcastJoinForcesOneCN(node *plan.Node, isEq bool) bool {
	switch node.JoinType {
	case plan.Node_OUTER, plan.Node_DEDUP:
		return true
	case plan.Node_LEFT, plan.Node_RIGHT, plan.Node_SEMI, plan.Node_ANTI, plan.Node_SINGLE:
		return isEq && node.IsRightJoin
	default:
		return false
	}
}

// CN ownership, not local worker count, determines colocation. This differs
// from scopesRunOnCoordinator, which requires one single-worker pipeline.
func (c *Compile) joinInputsOnCoordinator(probe, build []*Scope) bool {
	for _, scopes := range [2][]*Scope{probe, build} {
		for _, scope := range scopes {
			if !sameExecutionAddr(scope.NodeInfo.Addr, c.addr) {
				return false
			}
		}
	}
	return true
}

// Do not move a coordinator Window. A distributed shuffle can consume
// windows already running on their complete partition owners.
func (c *Compile) joinNeedsLocalWindow(node *plan.Node, probe, build []*Scope) bool {
	localInputs := c.joinInputsOnCoordinator(probe, build)
	if !node.Stats.HashmapStats.Shuffle && localInputs {
		return false
	}
	hasWindow := scopesContainOperator(probe, vm.Window) || scopesContainOperator(build, vm.Window)
	if hasWindow && localInputs && len(c.cnList) == 1 && sameExecutionAddr(c.cnList[0].Addr, c.addr) {
		// A coordinator-only shuffle never encodes the Window tree. Keep the
		// selected hash-join topology instead of silently forcing broadcast.
		// A CN-pinned source can add another receiver to shuffleJoinStageNodes;
		// retain the old fallback when that owner is not the coordinator.
		owner, pinned := sinkScanDependencyNode(probe, build)
		if !pinned || sameExecutionAddr(owner.Addr, c.addr) {
			return false
		}
	}
	if hasWindow && !localInputs && c.distributedWindowOwners() {
		h := node.Stats.HashmapStats
		if h.Shuffle && h.ShuffleMethod == plan.ShuffleMethod_Normal &&
			h.ShuffleTypeForMultiCN == plan.ShuffleTypeForMultiCN_Simple &&
			canReuseDistributedShuffleJoin(probe, c.cnList, len(probe)/len(c.cnList)) &&
			canReuseDistributedShuffleJoin(build, c.cnList, len(build)/len(c.cnList)) {
			if _, pinned := sinkScanDependencyNode(probe, build); !pinned {
				return false
			}
		}
	}
	return hasWindow
}

// The coordinator may be outside the selected worker set. Do not expand that
// set just because a local-only operator has already produced some rows there.
func (c *Compile) coordinatorQueryWorker() (engine.Node, bool) {
	if c.addr != "" {
		for _, worker := range c.cnList {
			if sameExecutionAddr(worker.Addr, c.addr) {
				return worker, true
			}
		}
	}
	return engine.Node{}, false
}

// Request independent streams only from immediate children. The actual
// placement still depends on the owner and dependencies of both inputs.
func (c *Compile) localRepartitionBuckets(node *plan.Node) int {
	if len(c.cnList) < 2 || c.execType != plan2.ExecTypeAP_MULTICN || c.isPrepare ||
		node.Stats == nil || node.Stats.HashmapStats == nil || !node.Stats.HashmapStats.Shuffle ||
		node.Stats.Dop <= 1 || node.Stats.HashmapStats.ShuffleMethod != plan.ShuffleMethod_Normal ||
		c.pn.GetQuery() == nil || c.pn.GetQuery().StmtType != plan.Query_SELECT {
		return 0
	}
	switch node.JoinType {
	case plan.Node_INNER, plan.Node_LEFT, plan.Node_RIGHT, plan.Node_OUTER, plan.Node_SEMI, plan.Node_ANTI:
	default:
		return 0
	}
	worker, ok := c.coordinatorQueryWorker()
	if !ok || int(node.Stats.Dop) > worker.Mcpu || c.requiresCoordinator(node) ||
		hasODKUParentLookup(node) || containsStatementInvariantDiagnosticInList(c.proc, node.OnList) {
		return 0
	}
	return int(node.Stats.Dop)
}

func (c *Compile) localShuffleInput(scopes []*Scope, buckets int) bool {
	if len(scopes) == 1 {
		return c.scopesRunOnCoordinator(scopes)
	}
	if len(scopes) == 0 || len(scopes) > buckets {
		return false
	}
	for _, s := range scopes {
		if s == nil || s.IsEnd || s.IsRemote || s.HasPartialResults ||
			s.NodeInfo.Mcpu != 1 || !sameExecutionAddr(s.NodeInfo.Addr, c.addr) || s.RootOp == nil {
			return false
		}
		op := s.RootOp
		if op.OpType() == vm.Projection && op.GetOperatorBase().NumChildren() == 1 {
			op = op.GetOperatorBase().GetChildren(0)
		}
		if op.OpType() != vm.Window {
			return false
		}
	}
	return true
}

// Local Window pipelines need no remote encoding. Keep the original
// fallback for remote or pinned inputs and for existing shuffle reuse.
func (c *Compile) coordinatorWindowShuffle(node *plan.Node, probe, build []*Scope) (engine.Node, bool) {
	if len(c.cnList) < 2 || !node.Stats.HashmapStats.Shuffle ||
		node.Stats.Dop <= 1 || node.Stats.HashmapStats.ShuffleMethod != plan.ShuffleMethod_Normal {
		return engine.Node{}, false
	}
	buckets := 0
	if len(probe) > 1 || len(build) > 1 {
		buckets = c.localRepartitionBuckets(node)
	}
	if !c.localShuffleInput(probe, buckets) || !c.localShuffleInput(build, buckets) {
		return engine.Node{}, false
	}
	if _, pinned := sinkScanDependencyNode(probe, build); pinned {
		return engine.Node{}, false
	}
	worker, ok := c.coordinatorQueryWorker()
	return worker, ok && int(node.Stats.Dop) <= worker.Mcpu
}

// JoinMap is a process-local dependency, not a remotely transported result.
// With a single probe, a remote build on another CN cannot publish its map to
// that probe. Merge batches first and construct both join operators locally.
// Local SINK_SCAN/foreign inputs must also stay with their owning process;
// attaching such a build below a remote probe does not relocate that state.
// Shuffle has its own owner-aware stage placement and does not use this path.
func (c *Compile) colocateBroadcastJoinInputs(probe, build []*Scope) ([]*Scope, []*Scope) {
	// Preserve already-local parallel pipelines and their probe fanout.
	if c.joinInputsOnCoordinator(probe, build) {
		return probe, build
	}
	_, hasLocalInput := sinkScanDependencyNode(probe, build)
	remoteBuildMismatch := len(probe) == 1 && c.IsSingleScope(build) &&
		build[0].Magic == Remote && !sameExecutionNode(probe[0].NodeInfo, build[0].NodeInfo)
	if !hasLocalInput && !remoteBuildMismatch {
		return probe, build
	}
	if !c.scopesRunOnCoordinator(probe) {
		probe = []*Scope{c.newMergeScope(probe)}
	}
	if !c.scopesRunOnCoordinator(build) {
		build = []*Scope{c.newMergeScope(build)}
	}
	return probe, build
}
