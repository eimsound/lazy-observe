package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	entschema "entgo.io/ent/schema"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
)

// AIAgentToken stores administrator-managed Issue AI Agent bearer tokens
// (prefix loa_, SHA-256 digest only; ADR 0009, ADR 0019).
type AIAgentToken struct{ ent.Schema }

func (AIAgentToken) Annotations() []entschema.Annotation {
	return []entschema.Annotation{entsql.Annotation{Table: "ai_agent_tokens"}}
}

func (AIAgentToken) Fields() []ent.Field {
	return []ent.Field{
		field.String("name").NotEmpty(),
		field.String("token_hash").NotEmpty().Unique().Sensitive(),
		field.String("prefix").NotEmpty(),
		field.String("created_by").NotEmpty(),
		field.Time("created_at").Default(UTCNow).Immutable(),
		field.Time("revoked_at").Optional().Nillable(),
		field.Time("last_used_at").Optional().Nillable(),
	}
}

func (AIAgentToken) Edges() []ent.Edge {
	return []ent.Edge{
		edge.To("agents", AIAgent.Type).Annotations(entsql.OnDelete(entsql.SetNull)),
	}
}
