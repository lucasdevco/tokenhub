package server

import (
	"context"
	"errors"

	"github.com/lucasdevco/tokenhub/internal/infra/db"
	"github.com/lucasdevco/tokenhub/internal/protocol"
	"github.com/lucasdevco/tokenhub/internal/routing"
	"github.com/lucasdevco/tokenhub/internal/usecase/relay"
)

// routingAdapter bridges *routing.Router to relay.Router and gateway.ModelLister
// without coupling internal/routing to internal/usecase/relay or internal/transport/gateway.
type routingAdapter struct {
	router *routing.Router
}

func (a routingAdapter) Precheck(ctx context.Context, q relay.RouteQuery) (relay.RoutePlan, error) {
	res, err := a.router.Precheck(ctx, routing.PrecheckQuery{
		TenantID: q.TenantID,
		Group:    q.Group,
		Model:    q.Model,
		Format:   q.Format,
	})
	if err != nil {
		if errors.Is(err, routing.ErrNoAvailableChannel) {
			return relay.RoutePlan{}, relay.ErrNoAvailableChannel
		}
		return relay.RoutePlan{}, err
	}
	return relay.RoutePlan{
		MaxAttempts:        res.MaxAttempts,
		MaxGroupMultiplier: res.MaxGroupMultiplier,
	}, nil
}

func (a routingAdapter) Select(ctx context.Context, q relay.SelectQuery) (protocol.Target, error) {
	exclude := make([]routing.TriedTarget, len(q.Exclude))
	for i, ex := range q.Exclude {
		exclude[i] = routing.TriedTarget{ChannelID: ex.ChannelID, KeyID: ex.KeyID}
	}
	target, err := a.router.Select(ctx, routing.SelectQuery{
		TenantID:     q.TenantID,
		Group:        q.Group,
		Model:        q.Model,
		Format:       q.Format,
		AttemptIndex: q.AttemptIndex,
		Exclude:      exclude,
	})
	if err != nil {
		if errors.Is(err, routing.ErrNoAvailableChannel) {
			return protocol.Target{}, relay.ErrNoAvailableChannel
		}
		return protocol.Target{}, err
	}
	return target, nil
}

func (a routingAdapter) RecordOutcome(target protocol.Target, report protocol.ExecutionReport, err error) {
	a.router.RecordOutcome(target, report, err)
}

func (a routingAdapter) ListModels(_ context.Context, group string) []string {
	return a.router.ListModels(group)
}

// syncConfigUpstreams seeds YAML-configured upstreams into Core DB so static
// config deployments run through the same DB -> atomic.Pointer[Snapshot] path.
func syncConfigUpstreams(ctx context.Context, store *db.Store, repo *routing.Repository, upstreams []UpstreamConfig) error {
	if len(upstreams) == 0 {
		return nil
	}
	return store.InTx(ctx, func(tx db.Tx) error {
		for _, u := range upstreams {
			proxyEnabled := true
			if u.ProxyEnabled != nil {
				proxyEnabled = *u.ProxyEnabled
			}
			ch := routing.Channel{
				ID:           u.ID,
				Name:         u.Name,
				Format:       protocol.Format(u.Format),
				BaseURL:      u.BaseURL,
				AuthHeader:   u.AuthHeader,
				GroupID:      "default",
				Priority:     u.Priority,
				Weight:       100,
				Enabled:      true,
				ProxyEnabled: proxyEnabled,
				Models:       u.Models,
				ModelMapping: u.ModelMapping,
			}
			if err := repo.SaveChannelTx(ctx, tx, ch); err != nil {
				return err
			}
			key := routing.ChannelKey{
				ID:        u.ID + "-default",
				ChannelID: u.ID,
				Name:      "default",
				APIKey:    u.APIKey,
				Weight:    100,
				Enabled:   true,
			}
			if err := repo.SaveChannelKeyTx(ctx, tx, key); err != nil {
				return err
			}
		}
		return nil
	})
}
