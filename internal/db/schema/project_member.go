package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// ProjectMember grants a non-admin user an explicit role within one project (ADR 0018).
type ProjectMember struct {
	ent.Schema
}

func (ProjectMember) Fields() []ent.Field {
	return []ent.Field{
		field.Int("project_id"),
		field.Int("user_id"),
		field.Enum("role").Values("member", "viewer"),
		field.Time("created_at").Default(UTCNow).Immutable(),
		field.Time("updated_at").Default(UTCNow).UpdateDefault(UTCNow),
	}
}

func (ProjectMember) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("project", Project.Type).
			Ref("project_members").
			Field("project_id").
			Unique().
			Required(),
		edge.From("user", User.Type).
			Ref("project_members").
			Field("user_id").
			Unique().
			Required(),
	}
}

func (ProjectMember) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("project_id", "user_id").Unique(),
		index.Fields("project_id"),
		index.Fields("user_id"),
	}
}
