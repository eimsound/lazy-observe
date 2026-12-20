package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	entschema "entgo.io/ent/schema"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// AIAgent records registered embedded or external Issue AI Agent instances and
// their database-clock heartbeats for operator visibility and liveness hints.
type AIAgent struct{ ent.Schema }

func (AIAgent) Annotations() []entschema.Annotation {
	return []entschema.Annotation{entsql.Annotation{Table: "ai_agents"}}
}

func (AIAgent) Fields() []ent.Field {
	return []ent.Field{
		field.String("instance_id").NotEmpty().Unique(),
		field.Int("token_id").Optional().Nillable(),
		field.String("name").NotEmpty(),
		field.Enum("mode").Values("embedded", "external"),
		field.String("version").NotEmpty(),
		field.String("protocol_version").NotEmpty(),
		field.Int("concurrency").Positive(),
		field.Time("registered_at").Default(UTCNow).Immutable(),
		field.Time("last_heartbeat_at"),
	}
}

func (AIAgent) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("token", AIAgentToken.Type).
			Ref("agents").
			Field("token_id").
			Unique(),
	}
}

func (AIAgent) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("last_heartbeat_at").
			StorageKey("ai_agents_last_heartbeat_at"),
		index.Fields("token_id").
			StorageKey("ai_agents_token_id").
			Annotations(entsql.IndexWhere("token_id IS NOT NULL")),
	}
}
