package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
)

// User is a local lazy-observe account.
type User struct {
	ent.Schema
}

func (User) Fields() []ent.Field {
	return []ent.Field{
		field.String("username").NotEmpty().Unique(),
		field.String("password_hash").NotEmpty().Sensitive(),
		// Transitional 364-A: 364-B narrows users.role to ("admin", "user") after gateway and gateway tests cut over.
		field.Enum("role").Values("admin", "user", "member", "viewer"),
		field.String("display_name").Optional(),
		field.String("email").Optional().Unique(),
		field.Time("created_at").Default(UTCNow).Immutable(),
		field.Time("last_login_at").Optional(),
		// MustChangePassword blocks every API except reading the current user,
		// changing the own password, and logout until the password is changed.
		field.Bool("must_change_password").Default(false),
	}
}

func (User) Edges() []ent.Edge {
	return []ent.Edge{
		edge.To("sessions", Session.Type),
		edge.To("api_tokens", UserAPIToken.Type),
		edge.To("project_members", ProjectMember.Type),
	}
}
