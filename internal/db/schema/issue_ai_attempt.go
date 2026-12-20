package schema

import (
	"encoding/json"

	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	entschema "entgo.io/ent/schema"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// IssueAIAttempt stores one concrete model invocation attempt and its exact
// credential-free invocation record and provider facts.
type IssueAIAttempt struct{ ent.Schema }

func (IssueAIAttempt) Annotations() []entschema.Annotation {
	return []entschema.Annotation{entsql.Annotation{Table: "issue_ai_attempts"}}
}

func (IssueAIAttempt) Fields() []ent.Field {
	return []ent.Field{
		field.Int("job_id"),
		field.Int("seq").Positive(),
		field.Int64("claim_epoch").Positive(),
		field.Enum("status").
			Values("running", "succeeded", "failed", "lease_lost", "cancelled").
			Default("running"),
		field.String("error_class").Optional().Nillable(),
		field.Text("error_message").Optional().Nillable(),
		field.Int("http_status").Optional().Nillable().Min(100).Max(999),
		field.Text("system_prompt"),
		field.JSON("messages", json.RawMessage{}),
		field.JSON("model_params", map[string]any{}),
		field.String("provider").NotEmpty(),
		field.String("model").NotEmpty(),
		field.JSON("thinking_config", map[string]any{}).Optional(),
		field.String("base_url").NotEmpty(),
		field.String("protocol").NotEmpty(),
		field.Int("connect_timeout_seconds").Positive(),
		field.Int("total_timeout_seconds").Positive(),
		field.Int("max_response_bytes").Positive(),
		field.Text("response_content").Optional().Nillable(),
		field.Text("response_reasoning").Optional().Nillable(),
		field.JSON("tool_calls", json.RawMessage{}).Optional(),
		field.Text("raw_usage").Optional().Nillable(),
		field.Int64("input_tokens").Optional().Nillable().NonNegative(),
		field.Int64("output_tokens").Optional().Nillable().NonNegative(),
		field.Int64("total_tokens").Optional().Nillable().NonNegative(),
		field.Int64("reasoning_tokens").Optional().Nillable().NonNegative(),
		field.Int64("cache_read_tokens").Optional().Nillable().NonNegative(),
		field.Int64("cache_creation_tokens").Optional().Nillable().NonNegative(),
		field.String("provider_request_id").Optional().Nillable(),
		field.String("finish_reason").Optional().Nillable(),
		field.Text("parse_error").Optional().Nillable(),
		field.Bool("events_incomplete").Default(false),
		field.Time("started_at"),
		field.Time("finished_at").Optional().Nillable(),
		field.Time("next_retry_at").Optional().Nillable(),
	}
}

func (IssueAIAttempt) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("job", IssueAIJob.Type).
			Ref("attempts").
			Field("job_id").
			Unique().
			Required(),
		edge.To("events", IssueAIAttemptEvent.Type).
			Annotations(entsql.OnDelete(entsql.Cascade)),
	}
}

func (IssueAIAttempt) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("job_id", "seq").
			Unique().
			StorageKey("issue_ai_attempts_job_seq"),
		index.Fields("job_id", "claim_epoch").
			Unique().
			StorageKey("issue_ai_attempts_job_claim_epoch"),
	}
}
