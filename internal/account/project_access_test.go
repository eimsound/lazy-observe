package account_test

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/eimsound/lazy-observe/internal/account"
	"github.com/eimsound/lazy-observe/internal/meta"
)

type failingProjectAccessMetadata struct {
	account.Metadata
	getProjectErr    error
	projectBySlugErr error
	getMemberErr     error
	listProjectsErr  error
	listMembersErr   error
}

func (f *failingProjectAccessMetadata) GetProject(ctx context.Context, id int) (*meta.Project, error) {
	if f.getProjectErr != nil {
		return nil, f.getProjectErr
	}
	return f.Metadata.GetProject(ctx, id)
}

func (f *failingProjectAccessMetadata) ProjectBySlug(ctx context.Context, slug string) (meta.ProjectInfo, error) {
	if f.projectBySlugErr != nil {
		return meta.ProjectInfo{}, f.projectBySlugErr
	}
	return f.Metadata.ProjectBySlug(ctx, slug)
}

func (f *failingProjectAccessMetadata) GetProjectMember(
	ctx context.Context,
	projectID, userID int,
) (meta.ProjectMemberInfo, error) {
	if f.getMemberErr != nil {
		return meta.ProjectMemberInfo{}, f.getMemberErr
	}
	return f.Metadata.GetProjectMember(ctx, projectID, userID)
}

func (f *failingProjectAccessMetadata) ListProjects(ctx context.Context) ([]*meta.Project, error) {
	if f.listProjectsErr != nil {
		return nil, f.listProjectsErr
	}
	return f.Metadata.ListProjects(ctx)
}

func (f *failingProjectAccessMetadata) ListUserProjectMemberships(
	ctx context.Context,
	userID int,
) ([]meta.ProjectMemberInfo, error) {
	if f.listMembersErr != nil {
		return nil, f.listMembersErr
	}
	return f.Metadata.ListUserProjectMemberships(ctx, userID)
}

func newTestAccountEnv(t *testing.T) (*meta.Store, *account.Manager) {
	t.Helper()
	store, err := meta.OpenStore(t.Context(), filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	manager := account.New(store, account.NewMetadataSessions(store), account.Options{
		LoginFailureDelay: noDelay,
	})
	return store, manager
}

func TestResolveProjectAccessByIDAndSlug(t *testing.T) {
	store, manager := newTestAccountEnv(t)
	ctx := t.Context()

	defaultProj, err := store.CreateProject(ctx, "Default", "default")
	if err != nil {
		t.Fatal(err)
	}
	selfProj, _, err := store.BootstrapSelfMonitoring(ctx, "lo_test-self-monitoring-derived-token-value")
	if err != nil {
		t.Fatal(err)
	}
	alpha, err := store.CreateProject(ctx, "Alpha", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	beta, err := store.CreateProject(ctx, "Beta", "beta")
	if err != nil {
		t.Fatal(err)
	}

	adminUser, err := store.CreateUser(ctx, "admin", "password-123", meta.RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	regularUser, err := store.CreateUser(ctx, "alice", "password-123", meta.RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	unassignedUser, err := store.CreateUser(ctx, "bob", "password-123", meta.RoleUser)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := store.UpsertProjectMember(ctx, alpha.ID, regularUser.ID, meta.ProjectRoleViewer); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertProjectMember(ctx, selfProj.ID, regularUser.ID, meta.ProjectRoleMember); err != nil {
		t.Fatal(err)
	}

	// Nonexistent project returns CodeProjectNotFound even for a user with zero projects.
	bobSession := account.AccessSubject{UserID: unassignedUser.ID, GlobalRole: meta.RoleUser}
	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"missing id", func() error { _, e := manager.ResolveProjectAccessByID(ctx, bobSession, 999999); return e }},
		{"zero id", func() error { _, e := manager.ResolveProjectAccessByID(ctx, bobSession, 0); return e }},
		{"missing slug", func() error { _, e := manager.ResolveProjectAccessBySlug(ctx, bobSession, "missing"); return e }},
		{"empty slug", func() error { _, e := manager.ResolveProjectAccessBySlug(ctx, bobSession, "  "); return e }},
	} {
		if err := tc.call(); account.Code(err) != account.CodeProjectNotFound {
			t.Fatalf("%s: code=%v err=%v, want %s", tc.name, account.Code(err), err, account.CodeProjectNotFound)
		}
	}

	// Existing projects without membership (including default and lazy-observe) return CodeProjectForbidden.
	for _, projID := range []int{defaultProj.ID, selfProj.ID, alpha.ID, beta.ID} {
		if _, err := manager.ResolveProjectAccessByID(
			ctx,
			bobSession,
			projID,
		); account.Code(
			err,
		) != account.CodeProjectForbidden {
			t.Fatalf(
				"unassigned user project %d: code=%v err=%v, want %s",
				projID,
				account.Code(err),
				err,
				account.CodeProjectForbidden,
			)
		}
	}

	// Explicit memberships resolve exact effective roles; missing project is forbidden.
	aliceSession := account.AccessSubject{UserID: regularUser.ID, GlobalRole: meta.RoleUser}
	gotAlpha, err := manager.ResolveProjectAccessByID(ctx, aliceSession, alpha.ID)
	if err != nil || gotAlpha.Project.ID != alpha.ID || gotAlpha.EffectiveRole != meta.ProjectRoleViewer {
		t.Fatalf("alice alpha access = (%#v, %v)", gotAlpha, err)
	}
	gotSelf, err := manager.ResolveProjectAccessBySlug(ctx, aliceSession, meta.SelfMonitoringProjectSlug)
	if err != nil || gotSelf.Project.ID != selfProj.ID || gotSelf.EffectiveRole != meta.ProjectRoleMember {
		t.Fatalf("alice lazy-observe access = (%#v, %v)", gotSelf, err)
	}
	if _, err := manager.ResolveProjectAccessBySlug(
		ctx,
		aliceSession,
		beta.Slug,
	); account.Code(
		err,
	) != account.CodeProjectForbidden {
		t.Fatalf("alice beta code=%v, want %s", account.Code(err), account.CodeProjectForbidden)
	}

	// Global admin accesses every project implicitly, unless restricted by a selected_projects token.
	adminSession := account.AccessSubject{UserID: adminUser.ID, GlobalRole: meta.RoleAdmin}
	for _, slug := range []string{defaultProj.Slug, selfProj.Slug, alpha.Slug, beta.Slug} {
		got, err := manager.ResolveProjectAccessBySlug(ctx, adminSession, slug)
		if err != nil || got.EffectiveRole != meta.RoleAdmin {
			t.Fatalf("admin access %q = (%#v, %v)", slug, got, err)
		}
	}

	// Token scope enforcement (including empty selected_projects and unrecognized non-empty scope).
	aliceAllToken := account.AccessSubject{
		UserID:     regularUser.ID,
		GlobalRole: meta.RoleUser,
		TokenScope: meta.TokenScopeAllAccessible,
	}
	if got, err := manager.ResolveProjectAccessByID(ctx, aliceAllToken, alpha.ID); err != nil ||
		got.EffectiveRole != meta.ProjectRoleViewer {
		t.Fatalf("all_accessible token on alpha = (%#v, %v)", got, err)
	}

	aliceScoped := account.AccessSubject{
		UserID:          regularUser.ID,
		GlobalRole:      meta.RoleUser,
		TokenScope:      meta.TokenScopeSelectedProjects,
		TokenProjectIDs: []int{alpha.ID},
	}
	if got, err := manager.ResolveProjectAccessByID(ctx, aliceScoped, alpha.ID); err != nil ||
		got.EffectiveRole != meta.ProjectRoleViewer {
		t.Fatalf("selected_projects token on alpha = (%#v, %v)", got, err)
	}
	if _, err := manager.ResolveProjectAccessByID(
		ctx,
		aliceScoped,
		selfProj.ID,
	); account.Code(err) != account.CodeProjectForbidden {
		t.Fatalf(
			"selected_projects excluded selfProj code=%v, want %s",
			account.Code(err),
			account.CodeProjectForbidden,
		)
	}

	adminScoped := account.AccessSubject{
		UserID:          adminUser.ID,
		GlobalRole:      meta.RoleAdmin,
		TokenScope:      meta.TokenScopeSelectedProjects,
		TokenProjectIDs: []int{alpha.ID},
	}
	if got, err := manager.ResolveProjectAccessByID(ctx, adminScoped, alpha.ID); err != nil ||
		got.EffectiveRole != meta.RoleAdmin {
		t.Fatalf("admin selected_projects on alpha = (%#v, %v)", got, err)
	}
	if _, err := manager.ResolveProjectAccessByID(
		ctx,
		adminScoped,
		beta.ID,
	); account.Code(err) != account.CodeProjectForbidden {
		t.Fatalf(
			"admin selected_projects excluded beta code=%v, want %s",
			account.Code(err),
			account.CodeProjectForbidden,
		)
	}

	emptyScoped := account.AccessSubject{
		UserID:          adminUser.ID,
		GlobalRole:      meta.RoleAdmin,
		TokenScope:      meta.TokenScopeSelectedProjects,
		TokenProjectIDs: []int{},
	}
	if _, err := manager.ResolveProjectAccessByID(
		ctx,
		emptyScoped,
		alpha.ID,
	); account.Code(err) != account.CodeProjectForbidden {
		t.Fatalf("empty selected_projects must fail closed, got %v", account.Code(err))
	}

	unknownScope := account.AccessSubject{
		UserID:     adminUser.ID,
		GlobalRole: meta.RoleAdmin,
		TokenScope: "wildcard",
	}
	if _, err := manager.ResolveProjectAccessByID(
		ctx,
		unknownScope,
		alpha.ID,
	); account.Code(err) != account.CodeProjectForbidden {
		t.Fatalf("unknown TokenScope must fail closed, got %v", account.Code(err))
	}

	// Storage failures map to CodeUnavailable instead of 404/403.
	dbDown := errors.New("db unavailable")
	for _, tc := range []struct {
		name string
		stub *failingProjectAccessMetadata
		call func(*account.Manager) error
	}{
		{
			"get project error",
			&failingProjectAccessMetadata{Metadata: store, getProjectErr: dbDown},
			func(m *account.Manager) error {
				_, e := m.ResolveProjectAccessByID(ctx, adminSession, alpha.ID)
				return e
			},
		},
		{
			"project by slug error",
			&failingProjectAccessMetadata{Metadata: store, projectBySlugErr: dbDown},
			func(m *account.Manager) error {
				_, e := m.ResolveProjectAccessBySlug(ctx, adminSession, alpha.Slug)
				return e
			},
		},
		{
			"get member error",
			&failingProjectAccessMetadata{Metadata: store, getMemberErr: dbDown},
			func(m *account.Manager) error {
				_, e := m.ResolveProjectAccessByID(ctx, aliceSession, alpha.ID)
				return e
			},
		},
	} {
		failingMgr := account.New(tc.stub, account.NewMetadataSessions(store), account.Options{
			LoginFailureDelay: noDelay,
		})
		if err := tc.call(failingMgr); account.Code(err) != account.CodeUnavailable {
			t.Fatalf("%s: code=%v err=%v, want %s", tc.name, account.Code(err), err, account.CodeUnavailable)
		}
	}
}

func TestListAccessibleProjects(t *testing.T) {
	store, manager := newTestAccountEnv(t)
	ctx := t.Context()

	alpha, err := store.CreateProject(ctx, "Alpha", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	beta, err := store.CreateProject(ctx, "Beta", "beta")
	if err != nil {
		t.Fatal(err)
	}
	gamma, err := store.CreateProject(ctx, "Gamma", "gamma")
	if err != nil {
		t.Fatal(err)
	}

	adminUser, err := store.CreateUser(ctx, "admin", "password-123", meta.RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	alice, err := store.CreateUser(ctx, "alice", "password-123", meta.RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := store.CreateUser(ctx, "bob", "password-123", meta.RoleUser)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := store.UpsertProjectMember(ctx, alpha.ID, alice.ID, meta.ProjectRoleViewer); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertProjectMember(ctx, beta.ID, alice.ID, meta.ProjectRoleMember); err != nil {
		t.Fatal(err)
	}

	// Unassigned user sees empty slice.
	bobList, err := manager.ListAccessibleProjects(ctx, account.AccessSubject{
		UserID: bob.ID, GlobalRole: meta.RoleUser,
	})
	if err != nil || bobList == nil || len(bobList) != 0 {
		t.Fatalf("bob ListAccessibleProjects = (%#v, %v)", bobList, err)
	}

	// Admin sees all projects with effective role admin.
	adminList, err := manager.ListAccessibleProjects(ctx, account.AccessSubject{
		UserID: adminUser.ID, GlobalRole: meta.RoleAdmin,
	})
	if err != nil || len(adminList) != 3 {
		t.Fatalf("admin ListAccessibleProjects = (%#v, %v)", adminList, err)
	}
	for _, entry := range adminList {
		if entry.EffectiveRole != meta.RoleAdmin {
			t.Fatalf("admin entry role = %q, want admin", entry.EffectiveRole)
		}
	}

	// Alice sees alpha (viewer) and beta (member), intersected with token subset.
	aliceList, err := manager.ListAccessibleProjects(ctx, account.AccessSubject{
		UserID: alice.ID, GlobalRole: meta.RoleUser,
	})
	wantAlice := []account.ProjectAccess{
		{
			Project:       meta.ProjectInfo{ID: alpha.ID, Name: alpha.Name, Slug: alpha.Slug},
			CreatedAt:     alpha.CreatedAt,
			EffectiveRole: meta.ProjectRoleViewer,
		},
		{
			Project:       meta.ProjectInfo{ID: beta.ID, Name: beta.Name, Slug: beta.Slug},
			CreatedAt:     beta.CreatedAt,
			EffectiveRole: meta.ProjectRoleMember,
		},
	}
	if err != nil || !reflect.DeepEqual(aliceList, wantAlice) {
		t.Fatalf("alice ListAccessibleProjects = (%#v, %v), want %#v", aliceList, err, wantAlice)
	}

	// Token bound to [beta, gamma] intersects alice's access [alpha, beta] => only [beta].
	intersected, err := manager.ListAccessibleProjects(ctx, account.AccessSubject{
		UserID:          alice.ID,
		GlobalRole:      meta.RoleUser,
		TokenScope:      meta.TokenScopeSelectedProjects,
		TokenProjectIDs: []int{beta.ID, gamma.ID},
	})
	wantIntersected := []account.ProjectAccess{
		{
			Project:       meta.ProjectInfo{ID: beta.ID, Name: beta.Name, Slug: beta.Slug},
			CreatedAt:     beta.CreatedAt,
			EffectiveRole: meta.ProjectRoleMember,
		},
	}
	if err != nil || !reflect.DeepEqual(intersected, wantIntersected) {
		t.Fatalf("intersected ListAccessibleProjects = (%#v, %v), want %#v", intersected, err, wantIntersected)
	}

	// Empty selected_projects token or unknown scope returns empty slice (fail closed).
	emptyScopedList, err := manager.ListAccessibleProjects(ctx, account.AccessSubject{
		UserID:          adminUser.ID,
		GlobalRole:      meta.RoleAdmin,
		TokenScope:      meta.TokenScopeSelectedProjects,
		TokenProjectIDs: []int{},
	})
	if err != nil || emptyScopedList == nil || len(emptyScopedList) != 0 {
		t.Fatalf("empty selected_projects ListAccessibleProjects = (%#v, %v)", emptyScopedList, err)
	}
}

func TestCreateScopedAPITokenAndAuthenticateScopedUserToken(t *testing.T) {
	store, manager := newTestAccountEnv(t)
	ctx := t.Context()

	alpha, err := store.CreateProject(ctx, "Alpha", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	beta, err := store.CreateProject(ctx, "Beta", "beta")
	if err != nil {
		t.Fatal(err)
	}
	gamma, err := store.CreateProject(ctx, "Gamma", "gamma")
	if err != nil {
		t.Fatal(err)
	}

	alice, err := store.CreateUser(ctx, "alice-tok", "password-123", meta.RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertProjectMember(ctx, alpha.ID, alice.ID, meta.ProjectRoleMember); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertProjectMember(ctx, beta.ID, alice.ID, meta.ProjectRoleViewer); err != nil {
		t.Fatal(err)
	}
	aliceSession := account.AccessSubject{UserID: alice.ID, GlobalRole: meta.RoleUser}

	// Empty scope defaults to all_accessible.
	defaultInfo, defaultSecret, err := manager.CreateScopedAPIToken(ctx, aliceSession, "default-scope", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if defaultInfo.ProjectScope != meta.TokenScopeAllAccessible || len(defaultInfo.ProjectIDs) != 0 {
		t.Fatalf("defaultInfo = %#v", defaultInfo)
	}
	authDefault, err := manager.AuthenticateScopedUserToken(ctx, defaultSecret)
	if err != nil || authDefault.Subject.TokenScope != meta.TokenScopeAllAccessible ||
		len(authDefault.Subject.TokenProjectIDs) != 0 {
		t.Fatalf("authDefault = (%#v, %v)", authDefault, err)
	}

	// selected_projects deduplicates IDs and checks existence + user access.
	scopedInfo, scopedSecret, err := manager.CreateScopedAPIToken(
		ctx,
		aliceSession,
		"alpha-beta",
		meta.TokenScopeSelectedProjects,
		[]int{beta.ID, alpha.ID, beta.ID},
	)
	if err != nil {
		t.Fatal(err)
	}
	if scopedInfo.ProjectScope != meta.TokenScopeSelectedProjects ||
		!reflect.DeepEqual(scopedInfo.ProjectIDs, []int{alpha.ID, beta.ID}) {
		t.Fatalf("scopedInfo = %#v", scopedInfo)
	}
	authScoped, err := manager.AuthenticateScopedUserToken(ctx, scopedSecret)
	if err != nil || authScoped.User.ID != alice.ID ||
		authScoped.Subject.TokenScope != meta.TokenScopeSelectedProjects ||
		!reflect.DeepEqual(authScoped.Subject.TokenProjectIDs, []int{alpha.ID, beta.ID}) {
		t.Fatalf("authScoped = (%#v, %v)", authScoped, err)
	}

	tokens, err := manager.ListUserTokens(ctx, alice.ID)
	if err != nil || len(tokens) != 2 ||
		tokens[0].ProjectScope != meta.TokenScopeAllAccessible ||
		tokens[1].ProjectScope != meta.TokenScopeSelectedProjects ||
		!reflect.DeepEqual(tokens[1].ProjectIDs, []int{alpha.ID, beta.ID}) {
		t.Fatalf("ListUserTokens = (%#v, %v)", tokens, err)
	}

	// Reject nonexistent project with CodeProjectNotFound (before forbidden).
	if _, _, err := manager.CreateScopedAPIToken(
		ctx,
		aliceSession,
		"missing",
		meta.TokenScopeSelectedProjects,
		[]int{gamma.ID, 999999},
	); account.Code(err) != account.CodeProjectNotFound {
		t.Fatalf("missing project code=%v err=%v, want %s", account.Code(err), err, account.CodeProjectNotFound)
	}

	// Reject existing inaccessible project with CodeProjectForbidden.
	if _, _, err := manager.CreateScopedAPIToken(
		ctx,
		aliceSession,
		"forbidden",
		meta.TokenScopeSelectedProjects,
		[]int{alpha.ID, gamma.ID},
	); account.Code(err) != account.CodeProjectForbidden {
		t.Fatalf("inaccessible project code=%v err=%v, want %s", account.Code(err), err, account.CodeProjectForbidden)
	}

	// Validation rejections.
	for _, tc := range []struct {
		name     string
		scope    string
		ids      []int
		wantCode account.ErrorCode
	}{
		{"selected_projects empty", meta.TokenScopeSelectedProjects, nil, account.CodeInvalidRequest},
		{"selected_projects invalid id", meta.TokenScopeSelectedProjects, []int{0}, account.CodeInvalidRequest},
		{"all_accessible with ids", meta.TokenScopeAllAccessible, []int{alpha.ID}, account.CodeInvalidRequest},
		{"unknown scope", "custom", nil, account.CodeInvalidRequest},
	} {
		if _, _, err := manager.CreateScopedAPIToken(
			ctx,
			aliceSession,
			tc.name,
			tc.scope,
			tc.ids,
		); account.Code(err) != tc.wantCode {
			t.Fatalf("%s: code=%v err=%v, want %s", tc.name, account.Code(err), err, tc.wantCode)
		}
	}

	// A selected_projects caller cannot escalate to all_accessible or projects outside its subset.
	narrowSubject := account.AccessSubject{
		UserID:          alice.ID,
		GlobalRole:      meta.RoleUser,
		TokenScope:      meta.TokenScopeSelectedProjects,
		TokenProjectIDs: []int{alpha.ID},
	}
	if _, _, err := manager.CreateScopedAPIToken(
		ctx,
		narrowSubject,
		"escalate-all",
		meta.TokenScopeAllAccessible,
		nil,
	); account.Code(err) != account.CodeProjectForbidden {
		t.Fatalf(
			"scoped caller escalating to all_accessible code=%v, want %s",
			account.Code(err),
			account.CodeProjectForbidden,
		)
	}
	if _, _, err := manager.CreateScopedAPIToken(
		ctx,
		narrowSubject,
		"escalate-beta",
		meta.TokenScopeSelectedProjects,
		[]int{beta.ID},
	); account.Code(err) != account.CodeProjectForbidden {
		t.Fatalf("scoped caller escalating to beta code=%v, want %s", account.Code(err), account.CodeProjectForbidden)
	}

	// Revoked token cannot authenticate via AuthenticateScopedUserToken.
	if _, err := manager.RevokeUserToken(ctx, authScoped.User, scopedInfo.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.AuthenticateScopedUserToken(
		ctx,
		scopedSecret,
	); account.Code(err) != account.CodeInvalidCredentials {
		t.Fatalf("revoked token code=%v, want %s", account.Code(err), account.CodeInvalidCredentials)
	}
}
