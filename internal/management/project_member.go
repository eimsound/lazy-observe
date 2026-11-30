package management

import (
	"context"
	"strings"
	"time"

	"github.com/eimsound/lazy-observe/internal/meta"
)

const (
	auditProjectMemberUpsert = "project_member.upsert"
	auditProjectMemberDelete = "project_member.delete"
	auditProjectMemberTarget = "project_member"
)

// ProjectMemberView is the management representation of an explicit project membership.
type ProjectMemberView struct {
	ID          int
	ProjectID   int
	UserID      int
	Username    string
	DisplayName string
	Email       string
	Role        string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// UpsertProjectMemberInput carries the target project, user, and per-project role.
type UpsertProjectMemberInput struct {
	ProjectID int
	UserID    int
	Role      string
}

// ListProjectMembers lists explicit non-admin memberships for projectID.
func (m *Manager) ListProjectMembers(ctx context.Context, projectID int) ([]ProjectMemberView, error) {
	if _, err := m.store.GetProject(ctx, projectID); err != nil {
		_, managementErr := failedFromMetadata(AuditFacts{}, err)
		return nil, managementErr
	}
	members, err := m.store.ListProjectMembers(ctx, projectID)
	if err != nil {
		_, managementErr := failedFromMetadata(AuditFacts{}, err)
		return nil, managementErr
	}
	result := make([]ProjectMemberView, 0, len(members))
	for _, member := range members {
		result = append(result, projectMemberView(member))
	}
	return result, nil
}

// UpsertProjectMember adds or updates a non-admin user's role in a project,
// including explicit grants on the protected self-monitoring project (ADR 0018).
func (m *Manager) UpsertProjectMember(
	ctx context.Context,
	input UpsertProjectMemberInput,
) (ProjectMemberView, AuditFacts, error) {
	input.Role = strings.TrimSpace(input.Role)
	facts := AuditFacts{
		Action:        auditProjectMemberUpsert,
		TargetType:    auditProjectMemberTarget,
		TargetID:      input.UserID,
		TargetRole:    input.Role,
		ProjectID:     input.ProjectID,
		ChangedFields: []string{"role"},
	}
	if input.ProjectID <= 0 || input.UserID <= 0 {
		facts, managementErr := failed(facts, ErrorInvalidInput, "bad request")
		return ProjectMemberView{}, facts, managementErr
	}
	project, err := m.store.GetProject(ctx, input.ProjectID)
	if err != nil {
		facts, managementErr := failedFromMetadata(facts, err)
		return ProjectMemberView{}, facts, managementErr
	}
	facts.ProjectSlug = project.Slug

	// ADR 0018: lazy-observe stays protected against delete/rename/token changes,
	// while admins may grant non-admin users explicit access for collaborative triage.
	if input.Role != meta.ProjectRoleMember && input.Role != meta.ProjectRoleViewer {
		facts, managementErr := failed(facts, ErrorInvalidInput, "project member role must be member or viewer")
		return ProjectMemberView{}, facts, managementErr
	}

	targetUser, err := m.store.GetUser(ctx, input.UserID)
	if err != nil {
		facts, managementErr := failedFromMetadata(facts, err)
		return ProjectMemberView{}, facts, managementErr
	}
	facts.TargetName = targetUser.Username
	if targetUser.Role == meta.RoleAdmin {
		facts, managementErr := failed(
			facts,
			ErrorInvalidInput,
			"global admin users already have access to every project",
		)
		return ProjectMemberView{}, facts, managementErr
	}

	member, err := m.store.UpsertProjectMember(ctx, input.ProjectID, input.UserID, input.Role)
	if err != nil {
		facts, managementErr := failedFromMetadata(facts, err)
		return ProjectMemberView{}, facts, managementErr
	}
	view := projectMemberView(member)
	facts.TargetName = view.Username
	facts.TargetRole = view.Role
	facts.Success = true
	return view, facts, nil
}

// RemoveProjectMember revokes a non-admin user's explicit membership from a project,
// including memberships on the protected self-monitoring project (ADR 0018).
func (m *Manager) RemoveProjectMember(ctx context.Context, projectID, userID int) (AuditFacts, error) {
	facts := AuditFacts{
		Action:     auditProjectMemberDelete,
		TargetType: auditProjectMemberTarget,
		TargetID:   userID,
		ProjectID:  projectID,
	}
	if projectID <= 0 || userID <= 0 {
		return failed(facts, ErrorInvalidInput, "bad request")
	}
	project, err := m.store.GetProject(ctx, projectID)
	if err != nil {
		return failedFromMetadata(facts, err)
	}
	facts.ProjectSlug = project.Slug

	// ADR 0018: admins may remove non-admin memberships from lazy-observe.
	existing, err := m.store.GetProjectMember(ctx, projectID, userID)
	if err != nil {
		return failedFromMetadata(facts, err)
	}
	facts.TargetName = existing.Username
	facts.TargetRole = existing.Role

	if err := m.store.DeleteProjectMember(ctx, projectID, userID); err != nil {
		return failedFromMetadata(facts, err)
	}
	facts.Success = true
	return facts, nil
}

func projectMemberView(member meta.ProjectMemberInfo) ProjectMemberView {
	return ProjectMemberView{
		ID:          member.ID,
		ProjectID:   member.ProjectID,
		UserID:      member.UserID,
		Username:    member.Username,
		DisplayName: member.DisplayName,
		Email:       member.Email,
		Role:        member.Role,
		CreatedAt:   member.CreatedAt,
		UpdatedAt:   member.UpdatedAt,
	}
}
