package container

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
)

// ReapCheckers removes every checker of this scope created before the cutoff and returns the names removed
// (R73, the reaper's backstop for a teardown that failed). It works from labels: a container, network or keys
// volume must carry this scope and dojo.kind=checker, and its name must be the checker's own, so a disk's
// volumes (no kind label, other names) are never candidates. A network or keys volume whose container is gone
// counts as a checker too; one whose container is still young is left alone. An unknown creation time is
// never reaped. A failed removal is returned after the rest were tried, and the next pass retries it.
func (b *Backend) ReapCheckers(ctx context.Context, before time.Time) ([]string, error) {
	scope, kind := "dojo.scope="+b.cfg.Scope, "dojo.kind="+kindChecker
	ctrs, err := b.eng.ContainerList(ctx, scope, kind)
	if err != nil {
		return nil, err
	}
	vols, err := b.eng.VolumeList(ctx, scope, kind)
	if err != nil {
		return nil, err
	}
	nets, err := b.eng.NetworkList(ctx)
	if err != nil {
		return nil, err
	}
	live, due := map[string]bool{}, map[string]bool{}
	for _, c := range ctrs {
		if name, ok := b.checkerName(c.Labels); ok {
			live[name] = true
			due[name] = c.Created > 0 && time.Unix(c.Created, 0).Before(before)
		}
	}
	leftover := func(name string, ok bool, created string) {
		if t, err := time.Parse(time.RFC3339Nano, created); ok && !live[name] && err == nil && t.Before(before) {
			due[name] = true
		}
	}
	for _, v := range vols {
		name, ok := b.checkerName(v.Labels)
		leftover(name, ok && v.Name == name+"-keys", v.CreatedAt)
	}
	for _, n := range nets {
		name, ok := b.checkerName(n.Labels)
		leftover(name, ok && n.Name == name, n.Created)
	}
	b.liveMu.Lock()
	for name := range b.liveCheckers {
		delete(due, name)
	}
	b.liveMu.Unlock()
	var removed []string
	var errs []error
	for _, name := range slices.Sorted(func(yield func(string) bool) {
		for n, d := range due {
			if d && !yield(n) {
				return
			}
		}
	}) {
		rctx, cancel := context.WithTimeout(ctx, removeTimeout)
		err := b.removeChecker(rctx, name)
		cancel()
		if err != nil {
			errs = append(errs, fmt.Errorf("container: reap checker %s: %w", name, err))
			continue
		}
		removed = append(removed, name)
	}
	return removed, errors.Join(errs...)
}

// checkerName is the checker name its labels claim, when they are this scope's checker labels.
func (b *Backend) checkerName(l map[string]string) (string, bool) {
	id, err := uuid.Parse(l["dojo.machine"])
	if err != nil || l["dojo.scope"] != b.cfg.Scope || l["dojo.kind"] != kindChecker {
		return "", false
	}
	return machineName(id), true
}
