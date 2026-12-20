package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	entschema "entgo.io/ent/schema"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
)

// ProjectAIConfig stores per-project automatic Issue AI analysis and completion
// notification policy managed by administrators.
type ProjectAIConfig struct{ ent.Schema }

func (ProjectAIConfig) Annotations() []entschema.Annotation {
	return []entschema.Annotation{entsql.Annotation{Table: "project_ai_configs"}}
}

func (ProjectAIConfig) Fields() []ent.Field {
	return []ent.Field{
		field.Int("project_id").Unique(),
		field.Bool("automatic_issue_analysis_enabled").Default(false),
		field.Int64("automatic_daily_limit").Default(20).NonNegative(),
		field.Bool("notify_on_automatic_analysis").Default(false),
		field.Time("updated_at").Default(UTCNow).UpdateDefault(UTCNow),
		field.String("updated_by").Default(""),
	}
}

func (ProjectAIConfig) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("project", Project.Type).
			Ref("ai_config").
			Field("project_id").
			Unique().
			Required(),
	}
}
