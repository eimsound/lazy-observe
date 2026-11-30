package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// UserAPITokenProject binds a scoped user API token to an allowed project (ADR 0018).
type UserAPITokenProject struct {
	ent.Schema
}

func (UserAPITokenProject) Fields() []ent.Field {
	return []ent.Field{
		field.Int("token_id"),
		field.Int("project_id"),
	}
}

func (UserAPITokenProject) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("token", UserAPIToken.Type).
			Ref("token_projects").
			Field("token_id").
			Unique().
			Required(),
		edge.From("project", Project.Type).
			Ref("user_api_token_projects").
			Field("project_id").
			Unique().
			Required(),
	}
}

func (UserAPITokenProject) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("token_id", "project_id").Unique(),
		index.Fields("project_id"),
	}
}
