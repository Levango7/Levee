package main

import (
	"context"
	"sort"

	"github.com/nexus/levee/internal/approval"
	"github.com/nexus/levee/internal/state"
)

// labApprovalStore adapts the real state store to approval.Store, mirroring
// the production serve adapter rather than inventing a second approval path.
type labApprovalStore struct{ store state.Store }

func newLabApprovalStore(store state.Store) *labApprovalStore {
	return &labApprovalStore{store: store}
}

func (a *labApprovalStore) Create(ctx context.Context, ap *approval.Approval) error {
	sa, err := approval.StateApproval(ap)
	if err != nil {
		return err
	}
	return a.store.CreateApproval(ctx, sa)
}

func (a *labApprovalStore) Get(ctx context.Context, id string) (*approval.Approval, error) {
	sa, err := a.store.GetApproval(ctx, id)
	if err != nil {
		return nil, err
	}
	if sa == nil {
		return nil, nil
	}
	return approval.ApprovalFromState(sa)
}

func (a *labApprovalStore) Update(ctx context.Context, ap *approval.Approval) error {
	sa, err := approval.StateApproval(ap)
	if err != nil {
		return err
	}
	return a.store.UpdateApproval(ctx, sa)
}

func (a *labApprovalStore) UpdateIfPending(ctx context.Context, ap *approval.Approval) (bool, error) {
	sa, err := approval.StateApproval(ap)
	if err != nil {
		return false, err
	}
	return a.store.UpdateApprovalIfPending(ctx, sa)
}

func (a *labApprovalStore) ListPending(ctx context.Context) ([]*approval.Approval, error) {
	sas, err := a.store.ListApprovals(ctx, state.ApprovalFilter{Status: string(approval.StatusPending)})
	if err != nil {
		return nil, err
	}
	out := make([]*approval.Approval, 0, len(sas))
	for _, sa := range sas {
		ap, err := approval.ApprovalFromState(sa)
		if err != nil {
			continue
		}
		out = append(out, ap)
	}
	return out, nil
}

func (a *labApprovalStore) ListByRun(ctx context.Context, runID string) ([]*approval.Approval, error) {
	sas, err := a.store.ListApprovals(ctx, state.ApprovalFilter{RunID: runID})
	if err != nil {
		return nil, err
	}
	out := make([]*approval.Approval, 0, len(sas))
	for _, sa := range sas {
		ap, err := approval.ApprovalFromState(sa)
		if err != nil {
			continue
		}
		out = append(out, ap)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	return out, nil
}
