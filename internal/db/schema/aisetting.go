package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
)

// AISetting is the single-row (id = 1) runtime AI configuration managed by
// administrators from the web UI. The BYO API key is stored encrypted
// (api_key_ciphertext); plaintext keys never touch the database.
type AISetting struct {
	ent.Schema
}

func (AISetting) Fields() []ent.Field {
	return []ent.Field{
		field.Int("id").Immutable(), // fixed row id 1
		field.Bool("enabled").Default(false),
		field.String("provider").Default(""),
		field.String("base_url").Default(""),
		field.String("model").Default(""),
		field.String("api_key_ciphertext").Default(""),
		field.Int("max_tokens").Default(0),
		field.Int("issue_analysis_retry_count").Default(1).Min(0).Max(5),
		field.Int("issue_analysis_context_budget_bytes").Default(24576).Min(4096).Max(1048576),
		field.Int("issue_analysis_history_retention_days").Optional().Nillable().Min(1).Max(365),
		field.Int64("issue_analysis_max_output_tokens").Optional().Nillable().Min(1024),
		field.Int("issue_analysis_connect_timeout_seconds").Default(3).Min(1).Max(60),
		field.Int("issue_analysis_total_timeout_seconds").Default(300).Min(30).Max(3600),
		field.JSON("provider_settings", map[string]any{}).
			Default(func() map[string]any { return map[string]any{} }),
		field.Time("updated_at").Default(UTCNow).UpdateDefault(UTCNow),
		field.String("updated_by").Default(""),
	}
}
