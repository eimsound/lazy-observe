package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	entschema "entgo.io/ent/schema"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// IssueAIAttemptEvent stores one ordered reasoning or content chunk streamed
// during an Issue AI attempt for SSE replay and tailing.
type IssueAIAttemptEvent struct{ ent.Schema }

func (IssueAIAttemptEvent) Annotations() []entschema.Annotation {
	return []entschema.Annotation{entsql.Annotation{Table: "issue_ai_attempt_events"}}
}

func (IssueAIAttemptEvent) Fields() []ent.Field {
	return []ent.Field{
		field.Int64("id"),
		field.Int("attempt_id"),
		field.Int("seq").Positive(),
		field.Enum("kind").Values("reasoning", "content"),
		field.Text("data"),
		field.Time("created_at").Default(UTCNow).Immutable(),
	}
}

func (IssueAIAttemptEvent) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("attempt", IssueAIAttempt.Type).
			Ref("events").
			Field("attempt_id").
			Unique().
			Required(),
	}
}

func (IssueAIAttemptEvent) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("attempt_id", "seq").
			Unique().
			StorageKey("issue_ai_attempt_events_attempt_seq"),
	}
}
