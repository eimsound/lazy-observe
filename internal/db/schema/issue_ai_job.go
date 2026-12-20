package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	entschema "entgo.io/ent/schema"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// IssueAIJob is the durable platform-authoritative record for one Issue AI
// analysis run (ADR 0008, ADR 0019).
type IssueAIJob struct{ ent.Schema }

func (IssueAIJob) Annotations() []entschema.Annotation {
	return []entschema.Annotation{entsql.Annotation{Table: "issue_ai_jobs"}}
}

func (IssueAIJob) Fields() []ent.Field {
	return []ent.Field{
		field.Int("project_id"),
		field.Int("issue_id"),
		field.Enum("trigger").Values("automatic", "manual"),
		field.String("requested_by").Optional().Nillable(),
		field.Int("lifecycle_event_id").Optional().Nillable(),
		field.Enum("status").
			Values("pending", "running", "succeeded", "failed", "cancelled").
			Default("pending"),
		field.String("terminal_reason").Optional().Nillable(),
		field.Time("context_cutoff_at"),
		field.Int("max_attempts").Positive(),
		field.Int("context_budget_bytes").Positive(),
		field.Int("attempts_used").Default(0).NonNegative(),
		field.Int("prepare_failures").Default(0).NonNegative(),
		field.Time("eligible_at"),
		field.String("claim_owner").Optional().Nillable(),
		field.Int64("claim_epoch").Default(0).NonNegative(),
		field.Time("lease_until").Optional().Nillable(),
		field.Enum("completion_notice_state").
			Values("pending", "enqueued", "skipped").
			Optional().
			Nillable(),
		field.Time("created_at").Default(UTCNow).Immutable(),
		field.Time("started_at").Optional().Nillable(),
		field.Time("finished_at").Optional().Nillable(),
		field.Time("updated_at").Default(UTCNow).UpdateDefault(UTCNow),
	}
}

func (IssueAIJob) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("project", Project.Type).
			Ref("issue_ai_jobs").
			Field("project_id").
			Unique().
			Required(),
		edge.From("issue", Issue.Type).
			Ref("ai_jobs").
			Field("issue_id").
			Unique().
			Required(),
		edge.To("requests", IssueAIJobRequest.Type).
			Annotations(entsql.OnDelete(entsql.Cascade)),
		edge.To("context_snapshot", IssueAIContextSnapshot.Type).
			Unique().
			Annotations(entsql.OnDelete(entsql.Cascade)),
		edge.To("attempts", IssueAIAttempt.Type).
			Annotations(entsql.OnDelete(entsql.Cascade)),
	}
}

func (IssueAIJob) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("issue_id").
			Unique().
			StorageKey("issue_ai_jobs_active_issue").
			Annotations(entsql.IndexWhere("status IN ('pending', 'running')")),
		index.Fields("lifecycle_event_id").
			Unique().
			StorageKey("issue_ai_jobs_lifecycle_event_id").
			Annotations(entsql.IndexWhere("lifecycle_event_id IS NOT NULL")),
		index.Fields("status", "eligible_at", "created_at", "id").
			StorageKey("issue_ai_jobs_claim_due"),
		index.Fields("status", "lease_until").
			StorageKey("issue_ai_jobs_status_lease_until"),
		index.Fields("project_id", "trigger", "created_at").
			StorageKey("issue_ai_jobs_project_trigger_created"),
		index.Fields("issue_id", "created_at", "id").
			StorageKey("issue_ai_jobs_issue_created").
			Annotations(entsql.DescColumns("created_at", "id")),
		index.Fields("status", "finished_at", "id").
			StorageKey("issue_ai_jobs_status_finished"),
		index.Fields("completion_notice_state", "finished_at", "id").
			StorageKey("issue_ai_jobs_completion_notice_pending").
			Annotations(entsql.IndexWhere("completion_notice_state = 'pending'")),
	}
}
