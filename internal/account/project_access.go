package account

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/eimsound/lazy-observe/internal/meta"
)

// AccessSubject identifies the authenticated caller and any token-level project
// scope restriction carried by the credential (ADR 0018).
type AccessSubject struct {
	UserID          int
	GlobalRole      string
	TokenScope      string
	TokenProjectIDs []int
}

// ProjectAccess pairs a resolved project with the subject's effective role inside it.
type ProjectAccess struct {
	Project       meta.ProjectInfo
	CreatedAt     time.Time
	EffectiveRole string
}

// AuthenticatedToken represents a verified user API token and its normalized
// project access subject.
type AuthenticatedToken struct {
	User    User
	Subject AccessSubject
	TokenID int
}

// AuthenticateScopedUserToken verifies a user API token and returns the owner
// along with the token's project scope restriction.
func (m *Manager) AuthenticateScopedUserToken(ctx context.Context, token string) (AuthenticatedToken, error) {
	authToken, err := m.metadata.AuthenticateScopedUserAPIToken(ctx, token)
	if err != nil {
		if errors.Is(err, meta.ErrInvalidUserAPIToken) || meta.IsNotFound(err) {
			return AuthenticatedToken{}, &Error{Code: CodeInvalidCredentials, Cause: err}
		}
		return AuthenticatedToken{}, unavailable("user_api_token", AuditFacts{}, err)
	}
	u := userFromMeta(authToken.User)
	projectIDs := make([]int, len(authToken.ProjectIDs))
	copy(projectIDs, authToken.ProjectIDs)
	return AuthenticatedToken{
		User:    u,
		TokenID: authToken.TokenID,
		Subject: AccessSubject{
			UserID:          u.ID,
			GlobalRole:      u.Role,
			TokenScope:      authToken.ProjectScope,
			TokenProjectIDs: projectIDs,
		},
	}, nil
}

// ResolveProjectAccessByID verifies project existence and then computes whether
// subject can access the project and with what effective role.
func (m *Manager) ResolveProjectAccessByID(
	ctx context.Context,
	subject AccessSubject,
	projectID int,
) (ProjectAccess, error) {
	if projectID <= 0 {
		return ProjectAccess{}, &Error{Code: CodeProjectNotFound, Stage: "resolve_project"}
	}
	proj, err := m.metadata.GetProject(ctx, projectID)
	if err != nil {
		if meta.IsNotFound(err) {
			return ProjectAccess{}, &Error{Code: CodeProjectNotFound, Stage: "resolve_project", Cause: err}
		}
		return ProjectAccess{}, unavailable("resolve_project", AuditFacts{}, err)
	}
	access, err := m.resolveProjectAccess(ctx, subject, meta.ProjectInfo{ID: proj.ID, Name: proj.Name, Slug: proj.Slug})
	if err != nil {
		return ProjectAccess{}, err
	}
	access.CreatedAt = proj.CreatedAt
	return access, nil
}

// ResolveProjectAccessBySlug verifies project existence by slug and then computes
// whether subject can access the project and with what effective role.
func (m *Manager) ResolveProjectAccessBySlug(
	ctx context.Context,
	subject AccessSubject,
	slug string,
) (ProjectAccess, error) {
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return ProjectAccess{}, &Error{Code: CodeProjectNotFound, Stage: "resolve_project"}
	}
	proj, err := m.metadata.ProjectBySlug(ctx, slug)
	if err != nil {
		if meta.IsNotFound(err) {
			return ProjectAccess{}, &Error{Code: CodeProjectNotFound, Stage: "resolve_project", Cause: err}
		}
		return ProjectAccess{}, unavailable("resolve_project", AuditFacts{}, err)
	}
	return m.resolveProjectAccess(ctx, subject, proj)
}

func (m *Manager) resolveProjectAccess(
	ctx context.Context,
	subject AccessSubject,
	proj meta.ProjectInfo,
) (ProjectAccess, error) {
	if subject.UserID <= 0 {
		return ProjectAccess{}, &Error{Code: CodeProjectForbidden, Stage: "project_access"}
	}
	var baseRole string
	if subject.GlobalRole == meta.RoleAdmin {
		baseRole = meta.RoleAdmin
	} else {
		member, err := m.metadata.GetProjectMember(ctx, proj.ID, subject.UserID)
		if err != nil {
			if meta.IsNotFound(err) {
				return ProjectAccess{}, &Error{Code: CodeProjectForbidden, Stage: "project_access", Cause: err}
			}
			return ProjectAccess{}, unavailable("project_access", AuditFacts{}, err)
		}
		if member.Role != meta.ProjectRoleMember && member.Role != meta.ProjectRoleViewer {
			return ProjectAccess{}, &Error{Code: CodeProjectForbidden, Stage: "project_access"}
		}
		baseRole = member.Role
	}
	switch subject.TokenScope {
	case "", meta.TokenScopeAllAccessible:
		return ProjectAccess{Project: proj, EffectiveRole: baseRole}, nil
	case meta.TokenScopeSelectedProjects:
		if !slices.Contains(subject.TokenProjectIDs, proj.ID) {
			return ProjectAccess{}, &Error{Code: CodeProjectForbidden, Stage: "project_access"}
		}
		return ProjectAccess{Project: proj, EffectiveRole: baseRole}, nil
	default:
		// Fail closed on unrecognized non-empty token scopes.
		return ProjectAccess{}, &Error{Code: CodeProjectForbidden, Stage: "project_access"}
	}
}

// ListAccessibleProjects returns the intersection of projects the user can access
// and projects allowed by subject's token scope.
func (m *Manager) ListAccessibleProjects(ctx context.Context, subject AccessSubject) ([]ProjectAccess, error) {
	if subject.UserID <= 0 {
		return []ProjectAccess{}, nil
	}
	var allowedSet map[int]struct{}
	switch subject.TokenScope {
	case "", meta.TokenScopeAllAccessible:
	case meta.TokenScopeSelectedProjects:
		if len(subject.TokenProjectIDs) == 0 {
			return []ProjectAccess{}, nil
		}
		allowedSet = make(map[int]struct{}, len(subject.TokenProjectIDs))
		for _, pid := range subject.TokenProjectIDs {
			if pid > 0 {
				allowedSet[pid] = struct{}{}
			}
		}
		if len(allowedSet) == 0 {
			return []ProjectAccess{}, nil
		}
	default:
		// Fail closed on unrecognized non-empty token scopes.
		return []ProjectAccess{}, nil
	}

	projects, err := m.metadata.ListProjects(ctx)
	if err != nil {
		return nil, unavailable("list_projects", AuditFacts{}, err)
	}
	var memberRoles map[int]string
	if subject.GlobalRole != meta.RoleAdmin {
		memberships, err := m.metadata.ListUserProjectMemberships(ctx, subject.UserID)
		if err != nil {
			return nil, unavailable("list_project_memberships", AuditFacts{}, err)
		}
		memberRoles = make(map[int]string, len(memberships))
		for _, membership := range memberships {
			if membership.Role == meta.ProjectRoleMember || membership.Role == meta.ProjectRoleViewer {
				memberRoles[membership.ProjectID] = membership.Role
			}
		}
	}

	result := make([]ProjectAccess, 0, len(projects))
	for _, p := range projects {
		if allowedSet != nil {
			if _, ok := allowedSet[p.ID]; !ok {
				continue
			}
		}
		role := meta.RoleAdmin
		if subject.GlobalRole != meta.RoleAdmin {
			var ok bool
			role, ok = memberRoles[p.ID]
			if !ok {
				continue
			}
		}
		result = append(result, ProjectAccess{
			Project:       meta.ProjectInfo{ID: p.ID, Name: p.Name, Slug: p.Slug},
			CreatedAt:     p.CreatedAt,
			EffectiveRole: role,
		})
	}
	return result, nil
}

// CreateScopedAPIToken validates project scope and caller access before creating an
// immutable user API token in metadata persistence.
func (m *Manager) CreateScopedAPIToken(
	ctx context.Context,
	subject AccessSubject,
	name, projectScope string,
	projectIDs []int,
) (meta.UserAPITokenInfo, string, error) {
	name = strings.TrimSpace(name)
	projectScope = strings.TrimSpace(projectScope)
	if projectScope == "" {
		projectScope = meta.TokenScopeAllAccessible
	}
	facts := AuditFacts{
		Action:     "user_api_token.create",
		TargetType: "user_api_token",
		TargetName: name,
		TargetRole: subject.GlobalRole,
	}
	if subject.UserID <= 0 || name == "" {
		_, err := failure(facts, CodeInvalidRequest, "invalid_request", nil)
		return meta.UserAPITokenInfo{}, "", err
	}
	if subject.TokenScope != "" &&
		subject.TokenScope != meta.TokenScopeAllAccessible &&
		subject.TokenScope != meta.TokenScopeSelectedProjects {
		_, err := failure(facts, CodeProjectForbidden, string(CodeProjectForbidden), nil)
		return meta.UserAPITokenInfo{}, "", err
	}

	var deduped []int
	switch projectScope {
	case meta.TokenScopeAllAccessible:
		if len(projectIDs) > 0 {
			_, err := failure(facts, CodeInvalidRequest, "invalid_request", nil)
			return meta.UserAPITokenInfo{}, "", err
		}
		if subject.TokenScope == meta.TokenScopeSelectedProjects {
			_, err := failure(facts, CodeProjectForbidden, string(CodeProjectForbidden), nil)
			return meta.UserAPITokenInfo{}, "", err
		}
	case meta.TokenScopeSelectedProjects:
		if len(projectIDs) == 0 {
			_, err := failure(facts, CodeInvalidRequest, "invalid_request", nil)
			return meta.UserAPITokenInfo{}, "", err
		}
		seen := make(map[int]struct{}, len(projectIDs))
		deduped = make([]int, 0, len(projectIDs))
		for _, pid := range projectIDs {
			if pid <= 0 {
				_, err := failure(facts, CodeInvalidRequest, "invalid_request", nil)
				return meta.UserAPITokenInfo{}, "", err
			}
			if _, ok := seen[pid]; ok {
				continue
			}
			seen[pid] = struct{}{}
			deduped = append(deduped, pid)
		}
		sort.Ints(deduped)

		resolvedProjects := make([]meta.ProjectInfo, 0, len(deduped))
		for _, pid := range deduped {
			proj, err := m.metadata.GetProject(ctx, pid)
			if err != nil {
				if meta.IsNotFound(err) {
					_, notFoundErr := failure(facts, CodeProjectNotFound, string(CodeProjectNotFound), err)
					return meta.UserAPITokenInfo{}, "", notFoundErr
				}
				return meta.UserAPITokenInfo{}, "", unavailable("create_scoped_api_token", facts, err)
			}
			resolvedProjects = append(
				resolvedProjects,
				meta.ProjectInfo{ID: proj.ID, Name: proj.Name, Slug: proj.Slug},
			)
		}
		for _, proj := range resolvedProjects {
			if _, err := m.resolveProjectAccess(ctx, subject, proj); err != nil {
				code := Code(err)
				if code == CodeUnavailable {
					return meta.UserAPITokenInfo{}, "", unavailable("create_scoped_api_token", facts, err)
				}
				_, accessErr := failure(facts, code, string(code), err)
				return meta.UserAPITokenInfo{}, "", accessErr
			}
		}
	default:
		_, err := failure(facts, CodeInvalidRequest, "invalid_request", nil)
		return meta.UserAPITokenInfo{}, "", err
	}

	info, value, err := m.metadata.CreateScopedUserAPIToken(ctx, subject.UserID, name, projectScope, deduped)
	if err != nil {
		return meta.UserAPITokenInfo{}, "", classify("create_scoped_api_token", facts, err)
	}
	return info, value, nil
}
