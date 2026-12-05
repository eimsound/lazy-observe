package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

type NotificationChannel struct{ ent.Schema }

func (NotificationChannel) Fields() []ent.Field {
	return []ent.Field{
		field.Enum("type").Values("webhook", "feishu", "dingtalk", "wecom", "smtp", "slack"),
		field.String("name").NotEmpty(),
		field.JSON("config", map[string]any{}).Default(map[string]any{}),
		field.Bool("enabled").Default(true),
		field.Time("created_at").Default(UTCNow).Immutable(),
		field.Time("updated_at").Default(UTCNow).UpdateDefault(UTCNow),
		field.Int("project_id"),
	}
}

func (NotificationChannel) Indexes() []ent.Index {
	return []ent.Index{index.Fields("project_id", "name").Unique()}
}

func (NotificationChannel) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("project", Project.Type).Ref("notification_channels").Field("project_id").Unique().Required(),
		edge.From("rules", AlertRule.Type).Ref("channels"),
		edge.From("project_alert_configs", ProjectAlertConfig.Type).Ref("channels"),
	}
}
