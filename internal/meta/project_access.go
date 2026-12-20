package meta

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	dbent "github.com/eimsound/lazy-observe/internal/db/ent"
	"github.com/eimsound/lazy-observe/internal/db/ent/project"
	"github.com/eimsound/lazy-observe/internal/db/ent/projectmember"
	"github.com/eimsound/lazy-observe/internal/db/ent/user"
)

const (
	// RoleAdmin is the global administrator role (ADR 0018).
	RoleAdmin = "admin"
	// RoleUser is the standard non-admin global account role (ADR 0018).
	RoleUser = "user"
	// ProjectRoleMember grants read/write permissions within a specific project.
	ProjectRoleMember = "member"
	// ProjectRoleViewer grants read-only permissions within a specific project.
	ProjectRoleViewer = "viewer"
	// TokenScopeAllAccessible allows a user API token to access every project the user can access.
	TokenScopeAllAccessible = "all_accessible"
	// TokenScopeSelectedProjects restricts a user API token to a fixed project subset.
	TokenScopeSelectedProjects = "selected_projects"
)

// ErrInvalidArgument indicates that caller-supplied inputs failed metadata validation
// without leaking database error details across the persistence seam.
var ErrInvalidArgument = errors.New("invalid argument")

// IsInvalidArgument reports whether err represents a caller validation error.
func IsInvalidArgument(err error) bool {
	return errors.Is(err, ErrInvalidArgument)
}

// ProjectMemberInfo is the persistence-layer DTO for an explicit project membership.
type ProjectMemberInfo struct {
	ID          int       `json:"id"`
	ProjectID   int       `json:"project_id"`
	UserID      int       `json:"user_id"`
	Username    string    `json:"username"`
	DisplayName string    `json:"display_name,omitempty"`
	Email       string    `json:"email,omitempty"`
	Role        string    `json:"role"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// AuthenticatedUserAPIToken holds the resolved account and scope metadata for a
// verified user API token.
type AuthenticatedUserAPIToken struct {
	User         UserInfo `json:"user"`
	TokenID      int      `json:"token_id"`
	ProjectScope string   `json:"project_scope"`
	ProjectIDs   []int    `json:"project_ids"`
}

func validProjectMemberRole(role string) bool {
	return role == ProjectRoleMember || role == ProjectRoleViewer
}

func validTokenScope(scope string) bool {
	return scope == TokenScopeAllAccessible || scope == TokenScopeSelectedProjects
}

// ListProjectMembers returns all explicit project memberships for projectID ordered by user ID.
func (s *Store) ListProjectMembers(ctx context.Context, projectID int) ([]ProjectMemberInfo, error) {
	if projectID <= 0 {
		return nil, &NotFoundError{project.Label}
	}
	exists, err := s.client.Project.Query().Where(project.IDEQ(projectID)).Exist(ctx)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, &NotFoundError{project.Label}
	}
	rows, err := s.client.ProjectMember.Query().
		Where(projectmember.ProjectIDEQ(projectID)).
		WithUser().
		Order(orderAsc(projectmember.FieldUserID)).
		All(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]ProjectMemberInfo, 0, len(rows))
	for _, row := range rows {
		info, convErr := projectMemberInfoFromRow(row)
		if convErr != nil {
			return nil, convErr
		}
		result = append(result, info)
	}
	return result, nil
}

// GetProjectMember returns the explicit membership for userID in projectID.
func (s *Store) GetProjectMember(ctx context.Context, projectID, userID int) (ProjectMemberInfo, error) {
	if projectID <= 0 || userID <= 0 {
		return ProjectMemberInfo{}, &NotFoundError{projectmember.Label}
	}
	row, err := s.client.ProjectMember.Query().
		Where(projectmember.ProjectIDEQ(projectID), projectmember.UserIDEQ(userID)).
		WithUser().
		Only(ctx)
	if err != nil {
		if IsNotFound(err) {
			return ProjectMemberInfo{}, &NotFoundError{projectmember.Label}
		}
		return ProjectMemberInfo{}, err
	}
	return projectMemberInfoFromRow(row)
}

// UpsertProjectMember creates or updates a non-admin user's role in projectID atomically.
func (s *Store) UpsertProjectMember(
	ctx context.Context,
	projectID, userID int,
	role string,
) (ProjectMemberInfo, error) {
	role = strings.TrimSpace(role)
	if projectID <= 0 || userID <= 0 {
		return ProjectMemberInfo{}, fmt.Errorf("%w: project_id and user_id must be positive", ErrInvalidArgument)
	}
	if !validProjectMemberRole(role) {
		return ProjectMemberInfo{}, fmt.Errorf("%w: project member role must be member or viewer", ErrInvalidArgument)
	}

	sqlTx, txClient, err := s.beginAdminRoleTx(ctx, true)
	if err != nil {
		return ProjectMemberInfo{}, err
	}
	defer func() { _ = sqlTx.Rollback() }()

	projectExists, err := txClient.Project.Query().Where(project.IDEQ(projectID)).Exist(ctx)
	if err != nil {
		return ProjectMemberInfo{}, err
	}
	if !projectExists {
		return ProjectMemberInfo{}, &NotFoundError{project.Label}
	}

	u, err := txClient.User.Get(ctx, userID)
	if err != nil {
		if IsNotFound(err) {
			return ProjectMemberInfo{}, &NotFoundError{user.Label}
		}
		return ProjectMemberInfo{}, err
	}
	if u.Role == user.RoleAdmin {
		return ProjectMemberInfo{}, fmt.Errorf(
			"%w: global admin users cannot have explicit project memberships",
			ErrInvalidArgument,
		)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	existing, err := txClient.ProjectMember.Query().
		Where(projectmember.ProjectIDEQ(projectID), projectmember.UserIDEQ(userID)).
		Only(ctx)
	var saved *dbent.ProjectMember
	switch {
	case err == nil:
		saved, err = txClient.ProjectMember.UpdateOneID(existing.ID).
			SetRole(projectmember.Role(role)).
			SetUpdatedAt(now).
			Save(ctx)
	case IsNotFound(err):
		saved, err = txClient.ProjectMember.Create().
			SetProjectID(projectID).
			SetUserID(userID).
			SetRole(projectmember.Role(role)).
			SetCreatedAt(now).
			SetUpdatedAt(now).
			Save(ctx)
	default:
		return ProjectMemberInfo{}, err
	}
	if err != nil {
		return ProjectMemberInfo{}, err
	}
	if err := s.bumpAuthRevisionTx(ctx, sqlTx); err != nil {
		return ProjectMemberInfo{}, err
	}
	if err := s.commitAuthTx(sqlTx); err != nil {
		return ProjectMemberInfo{}, err
	}
	return projectMemberInfo(saved, u), nil
}

// DeleteProjectMember removes userID's explicit membership from projectID.
func (s *Store) DeleteProjectMember(ctx context.Context, projectID, userID int) error {
	if projectID <= 0 || userID <= 0 {
		return &NotFoundError{projectmember.Label}
	}
	sqlTx, txClient, err := s.beginAuthTx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = sqlTx.Rollback() }()

	n, err := txClient.ProjectMember.Delete().
		Where(projectmember.ProjectIDEQ(projectID), projectmember.UserIDEQ(userID)).
		Exec(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		return &NotFoundError{projectmember.Label}
	}
	if err := s.bumpAuthRevisionTx(ctx, sqlTx); err != nil {
		return err
	}
	return s.commitAuthTx(sqlTx)
}

// ListUserProjectMemberships returns all explicit project memberships for userID ordered by project ID.
func (s *Store) ListUserProjectMemberships(ctx context.Context, userID int) ([]ProjectMemberInfo, error) {
	if userID <= 0 {
		return []ProjectMemberInfo{}, nil
	}
	rows, err := s.client.ProjectMember.Query().
		Where(projectmember.UserIDEQ(userID)).
		WithUser().
		Order(orderAsc(projectmember.FieldProjectID)).
		All(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]ProjectMemberInfo, 0, len(rows))
	for _, row := range rows {
		info, convErr := projectMemberInfoFromRow(row)
		if convErr != nil {
			return nil, convErr
		}
		result = append(result, info)
	}
	return result, nil
}

func projectMemberInfoFromRow(row *dbent.ProjectMember) (ProjectMemberInfo, error) {
	u, err := row.Edges.UserOrErr()
	if err != nil {
		return ProjectMemberInfo{}, err
	}
	return projectMemberInfo(row, u), nil
}

func projectMemberInfo(row *dbent.ProjectMember, u *dbent.User) ProjectMemberInfo {
	return ProjectMemberInfo{
		ID:          row.ID,
		ProjectID:   row.ProjectID,
		UserID:      row.UserID,
		Username:    u.Username,
		DisplayName: u.DisplayName,
		Email:       u.Email,
		Role:        string(row.Role),
		CreatedAt:   row.CreatedAt.UTC().Truncate(time.Microsecond),
		UpdatedAt:   row.UpdatedAt.UTC().Truncate(time.Microsecond),
	}
}

func extractSortedTokenProjectIDs(links []*dbent.UserAPITokenProject) []int {
	if len(links) == 0 {
		return []int{}
	}
	seen := make(map[int]struct{}, len(links))
	ids := make([]int, 0, len(links))
	for _, link := range links {
		if _, ok := seen[link.ProjectID]; ok {
			continue
		}
		seen[link.ProjectID] = struct{}{}
		ids = append(ids, link.ProjectID)
	}
	sort.Ints(ids)
	return ids
}

func normalizeScopedProjectIDs(projectIDs []int) ([]int, error) {
	if len(projectIDs) == 0 {
		return []int{}, nil
	}
	seen := make(map[int]struct{}, len(projectIDs))
	deduped := make([]int, 0, len(projectIDs))
	for _, id := range projectIDs {
		if id <= 0 {
			return nil, fmt.Errorf("%w: project_id must be positive", ErrInvalidArgument)
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		deduped = append(deduped, id)
	}
	sort.Ints(deduped)
	return deduped, nil
}
