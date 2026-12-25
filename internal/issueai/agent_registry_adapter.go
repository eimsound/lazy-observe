package issueai

import (
	"context"

	"github.com/eimsound/lazy-observe/internal/meta"
)

type metaAgentStore interface {
	RegisterOrHeartbeatAIAgent(context.Context, meta.RegisterAIAgentInput) (meta.AIAgentInfo, error)
}

var _ metaAgentStore = (*meta.Store)(nil)

type metaAgentRegistry struct{ store metaAgentStore }

func NewMetaAgentRegistry(store metaAgentStore) AgentRegistryStore {
	if store == nil {
		return nil
	}
	return metaAgentRegistry{store}
}

func (r metaAgentRegistry) RegisterOrHeartbeatAIAgent(
	ctx context.Context,
	in AgentRegistration,
) (RegisteredAgent, error) {
	a, err := r.store.RegisterOrHeartbeatAIAgent(ctx, meta.RegisterAIAgentInput(in))
	if err != nil {
		return RegisteredAgent{}, err
	}
	return RegisteredAgent{
		ID:              a.ID,
		InstanceID:      a.InstanceID,
		TokenID:         a.TokenID,
		Name:            a.Name,
		Mode:            a.Mode,
		Version:         a.Version,
		ProtocolVersion: a.ProtocolVersion,
		Concurrency:     a.Concurrency,
		RegisteredAt:    a.RegisteredAt,
		LastHeartbeatAt: a.LastHeartbeatAt,
	}, nil
}
