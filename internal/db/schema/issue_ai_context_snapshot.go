package schema

import (
	"encoding/json"

	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	entschema "entgo.io/ent/schema"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
)

// IssueAIContextSnapshot stores the immutable, complete context assembled for
// one Issue AI job at its fixed context_cutoff_at.
type IssueAIContextSnapshot struct{ ent.Schema }

func (IssueAIContextSnapshot) Annotations() []entschema.Annotation {
	return []entschema.Annotation{entsql.Annotation{Table: "issue_ai_context_snapshots"}}
}

func (IssueAIContextSnapshot) Fields() []ent.Field {
	return []ent.Field{
		field.Int("job_id").Unique(),
		field.Text("context_text").NotEmpty(),
		field.String("digest").NotEmpty(),
		field.JSON("omission_manifest", json.RawMessage{}),
		field.Int("context_bytes").Positive(),
		field.Time("created_at").Default(UTCNow).Immutable(),
	}
}

func (IssueAIContextSnapshot) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("job", IssueAIJob.Type).
			Ref("context_snapshot").
			Field("job_id").
			Unique().
			Required(),
	}
}
