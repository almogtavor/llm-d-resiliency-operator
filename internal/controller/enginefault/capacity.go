// Copyright 2026 The llm-d Authors.
// SPDX-License-Identifier: Apache-2.0

package enginefault

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/llm-d/llm-d-resiliency-operator/internal/engine"
	"github.com/llm-d/llm-d-resiliency-operator/internal/workload"
)

func (fsm *controller) restore(ctx context.Context, next *Record, current *view, now time.Time) error {
	mode := fsm.config.CapacityRestore
	if mode == RestoreResetAll {
		if next.Incident != nil && next.Incident.TargetMembers > len(current.admitted) {
			return fsm.resetAll(ctx, next, ResetCapacity, "restoring capacity", now)
		}
		for _, state := range next.Members {
			if state == Excluded || state == Rejected {
				return fsm.resetAll(ctx, next, ResetCapacity, "restoring capacity", now)
			}
		}
		return nil
	}
	if inc := next.Incident; mode == RestoreResetPod && inc != nil && inc.TargetMembers > 0 {
		// A Pod that still serves cannot be reset, so its failed members are restarted in place, once per incident.
		// The same members are sent again only when a previous leader saved the restart and the call was lost.
		if failed := stranded(next); len(failed) > 0 {
			if fsm.eng.Capabilities().Restart && (len(inc.Restarted) == 0 || slices.Equal(failed, inc.Restarted)) {
				return fsm.restart(ctx, next, current, failed, now)
			}
			fsm.closeIncident(next, Shrunk, now)
		}
	}
	var targets []workload.PodRef
	for _, uid := range slices.Sorted(maps.Keys(next.Pods)) {
		saved := next.Pods[uid]
		if saved.Removing || !onlyExcluded(next, saved.Identity) {
			continue
		}
		if find(current.group, uid) == nil {
			forget(next, uid)
			continue
		}
		saved.Removing = true
		next.Pods[uid] = saved
		targets = append(targets, podRef(uid, &saved))
	}
	switch {
	case len(targets) == 0:
		return nil
	case mode == RestoreResetPod && !fsm.canReplace(next):
		for _, pod := range targets {
			keep(next, pod.UID)
		}
		return nil
	}
	if err := fsm.save(ctx, next); err != nil {
		return err
	}
	fsm.remove(ctx, next, targets, true)
	return nil
}

func (fsm *controller) restart(ctx context.Context, next *Record, current *view, ids []engine.MemberID, now time.Time) error {
	if fsm.would(fmt.Sprintf("restart %v in place", ids)) {
		return nil
	}
	next.Incident.Restarted = ids
	// The engine gives a restarted process a new member ID, so the old IDs are not seen again.
	for _, id := range ids {
		delete(next.Members, id)
	}
	if err := fsm.save(ctx, next); err != nil {
		return err
	}
	if err := fsm.eng.Restart(ctx, current.obs, ids); err != nil {
		fsm.called(err)
		fsm.closeIncident(next, Shrunk, now)
	}
	return nil
}

// stranded lists failed members in Pods that still hold admitted members.
func stranded(next *Record) []engine.MemberID {
	var ids []engine.MemberID
	for _, id := range slices.Sorted(maps.Keys(next.Members)) {
		if state := next.Members[id]; (state == Excluded || state == Rejected) && hasState(next, identityOf(id), Admitted) {
			ids = append(ids, id)
		}
	}
	return ids
}

func (fsm *controller) canReplace(next *Record) bool {
	capabilities := fsm.eng.Capabilities()
	return capabilities.Grow && (capabilities.RestoreSize == 0 ||
		(next.Incident != nil && next.Incident.TargetMembers == capabilities.RestoreSize))
}

func (fsm *controller) remove(ctx context.Context, next *Record, pods []workload.PodRef, record bool) {
	release := fsm.config.CapacityRestore == RestoreRelease
	if fsm.would(fmt.Sprintf("%s %v", fsm.config.CapacityRestore, pods)) {
		return
	}
	var err error
	if release {
		err = fsm.wl.Release(ctx, pods)
	} else {
		err = fsm.wl.Reset(ctx, pods)
	}
	unsupported := errors.Is(err, workload.ErrUnsupported)
	needsAll := next.Incident != nil && next.Incident.TargetMembers > 0
	split := unsupported && len(pods) > 1 && !needsAll
	switch {
	case record && !split && release:
		fsm.recorder.ReleaseRequested(pods, err)
	case record && !split:
		fsm.recorder.PodResetRequested(pods, err)
	}
	switch {
	case split:
		for _, pod := range pods {
			fsm.remove(ctx, next, []workload.PodRef{pod}, record)
		}
	case unsupported:
		for _, ref := range pods {
			keep(next, ref.UID)
		}
		if next.Incident != nil && next.Incident.TargetMembers > 0 {
			fsm.closeIncident(next, Shrunk, fsm.now().UTC())
		}
	default:
		fsm.called(err)
	}
}

// keep leaves a Pod as it is: its members stay out until the next group.
func keep(next *Record, uid string) {
	saved := next.Pods[uid]
	saved.Removing = false
	next.Pods[uid] = saved
	for id, state := range next.Members {
		if identityOf(id) == saved.Identity && state == Excluded {
			next.Members[id] = Rejected
		}
	}
}

func onlyExcluded(next *Record, identity string) bool {
	found := false
	for id, state := range next.Members {
		if identityOf(id) == identity {
			if state != Excluded {
				return false
			}
			found = true
		}
	}
	return found
}

func hasState(next *Record, identity string, state MemberState) bool {
	for id, memberState := range next.Members {
		if memberState == state && identityOf(id) == identity {
			return true
		}
	}
	return false
}
