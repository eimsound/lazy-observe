package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	entschema "entgo.io/ent/schema"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// IssueAIJobRequest records manual Issue AI idempotency keys so retries return
// the original job and cross-issue reuse is rejected with 409.
type IssueAIJobRequest struct{ ent.Schema }

func (IssueAIJobRequest) Annotations() []entschema.Annotation {
	return []entschema.Annotation{entsql.Annotation{Table: "issue_ai_job_requests"}}
}

func (IssueAIJobRequest) Fields() []ent.Field {
	return []ent.Field{
		field.Int("project_id"),
		field.String("actor").NotEmpty(),
		field.String("idempotency_key").NotEmpty(),
		field.Int("issue_id"),
		field.Int("job_id"),
		field.Bool("coalesced").Default(false),
		field.Time("created_at").Default(UTCNow).Immutable(),
	}
}

func (IssueAIJobRequest) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("project", Project.Type).
			Ref("issue_ai_job_requests").
			Field("project_id").
			Unique().
			Required(),
		edge.From("issue", Issue.Type).
			Ref("ai_job_requests").
			Field("issue_id").
			Unique().
			Required(),
		edge.From("job", IssueAIJob.Type).
			Ref("requests").
			Field("job_id").
			Unique().
			Required(),
	}
}

func (IssueAIJobRequest) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("project_id", "actor", "idempotency_key").
			Unique().
			StorageKey("issue_ai_job_requests_project_actor_key"),
		index.Fields("job_id").
			StorageKey("issue_ai_job_requests_job_id"),
		index.Fields("issue_id").
			StorageKey("issue_ai_job_requests_issue_id"),
	}
}
