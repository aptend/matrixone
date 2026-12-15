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
	"github.com/matrixorigin/matrixone/pkg/sql/colexec/hashbuild"
	plan2 "github.com/matrixorigin/matrixone/pkg/sql/plan"
	"github.com/matrixorigin/matrixone/pkg/vm"
)

// Called only after compileBuildSideForBroadcastJoin has made its input
// complete. A lone HashBuild elsewhere is not evidence of complete keys.
func (c *Compile) noteCompleteBroadcastBuild(op vm.Operator) vm.Operator {
	build, ok := op.(*hashbuild.HashBuild)
	if !ok || build.IsShuffle {
		return op
	}
	if c.completeBroadcastBuilds == nil {
		if c.execType != plan2.ExecTypeAP_MULTICN || !build.RuntimeFilterSpec.GetScalarPredicate() {
			return op
		}
		c.completeBroadcastBuilds = make(map[vm.Operator]bool)
	}
	c.completeBroadcastBuilds[op] = true
	return op
}

func (c *Compile) completeFilterPublisher(producer *Scope, tag int32) *hashbuild.HashBuild {
	if producer.NodeInfo.Mcpu != 1 {
		return nil
	}
	var publisher *hashbuild.HashBuild
	_ = vm.HandleAllOp(producer.RootOp, func(_ vm.Operator, op vm.Operator) error {
		if build, ok := op.(*hashbuild.HashBuild); ok && build.RuntimeFilterSpec.GetTag() == tag &&
			!build.IsShuffle && c.completeBroadcastBuilds[op] {
			publisher = build
		}
		return nil
	})
	return publisher
}

// runtimeFilterBoardOwners returns nil when eager startup and board ownership
// cannot be proved. The boolean distinguishes remote from local-only trees.
func (c *Compile) runtimeFilterBoardOwners(roots []*Scope) (map[*Scope]string, bool) {
	safe := !c.IsTpQuery() && len(c.dependentSourceScopes) == 0 && c.proc != nil && c.proc.GetMessageBoard() != nil
	// The coordinator has its own message board. Eager RemoteRun fragments on
	// another CN share the statement's remote execution generation and board.
	// A nested inter-CN hop (including back to the coordinator) is not proved
	// to share the board of an independently scheduled publisher.
	remoteAllowed := c.execType == plan2.ExecTypeAP_MULTICN && !c.isPrepare && c.addr != ""
	workers := make(map[string]bool, len(c.cnList))
	for _, worker := range c.cnList {
		workers[worker.Addr] = true
	}
	visited := make(map[*Scope]string)
	hasRemote := false
	var walk func(*Scope, string)
	walk = func(scope *Scope, owner string) {
		if scope == nil || !safe {
			return
		}
		addr := scope.NodeInfo.Addr
		if addr == "" && owner != c.addr {
			safe = false
			return
		}
		if addr != "" && addr != owner {
			if !remoteAllowed || owner != c.addr || scope.Magic != Remote || !workers[addr] {
				safe = false
				return
			}
			owner = addr
			hasRemote = true
		}
		if previous, ok := visited[scope]; ok {
			safe = safe && previous == owner
			return
		}
		visited[scope] = owner
		if scope.IsRemote || scope.LazyPreScopes || len(scope.lazyRemoteFragmentCounts) != 0 ||
			(scope.Magic != Normal && scope.Magic != Merge && scope.Magic != Remote) ||
			(scope.Magic == Normal && len(scope.PreScopes) != 0) ||
			(scope.Magic == Remote && scope.NodeInfo.Addr != owner) ||
			scope.Proc == nil || scope.Proc.GetMessageBoard() != c.proc.GetMessageBoard() {
			safe = false
			return
		}
		for _, child := range scope.PreScopes {
			walk(child, owner)
		}
	}
	if safe {
		for _, root := range roots {
			walk(root, c.addr)
		}
	}
	if !safe {
		return nil, false
	}
	return visited, hasRemote
}

func (c *Compile) validateDeepRuntimeFilterTopology(tags []int32, logicalSafe bool, roots []*Scope) {
	if len(tags) == 0 {
		return
	}
	topology := collectRuntimeFilterTopology(roots, tags)
	visited, hasRemote := c.runtimeFilterBoardOwners(roots)
	for _, tag := range tags {
		producers, consumers := topology.producers[tag], topology.consumers[tag]
		admitted := logicalSafe && visited != nil && len(producers) > 0 && len(consumers) > 0
		if admitted && hasRemote {
			// Compare actual board domains, not merely logical worker IDs.
			publishers := make(map[string]bool, len(producers))
			for _, producer := range producers {
				owner := visited[producer]
				if _, duplicate := publishers[owner]; duplicate {
					admitted = false
					break
				}
				publishers[owner] = false
			}
			for _, consumer := range consumers {
				owner := visited[consumer]
				if _, exists := publishers[owner]; !exists {
					admitted = false
					break
				}
				publishers[owner] = true
			}
			for _, matched := range publishers {
				admitted = admitted && matched
			}
		} else {
			admitted = admitted && len(producers) == 1
		}
		for _, producer := range producers {
			if !admitted {
				break
			}
			admitted = c.completeFilterPublisher(producer, tag) != nil
		}
		if !admitted {
			// This removes the publisher and installs private source-node views,
			// so initialization/remote representation cannot restore a scan wait.
			disableOptionalRuntimeFilter(tag, topology)
		}
	}
}
