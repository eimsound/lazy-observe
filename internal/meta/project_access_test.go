package meta

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestProjectMemberCRUDAndValidation(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		projA, err := store.CreateProject(ctx, "Alpha", "alpha")
		if err != nil {
			t.Fatal(err)
		}
		projB, err := store.CreateProject(ctx, "Beta", "beta")
		if err != nil {
			t.Fatal(err)
		}
		alice, err := store.CreateManagedUser(ctx, ManagedUserCreate{
			Username:    "alice",
			Password:    "password-123",
			Role:        RoleUser,
			DisplayName: "Alice",
			Email:       "alice@example.com",
		})
		if err != nil {
			t.Fatal(err)
		}
		bob, err := store.CreateUser(ctx, "bob", "password-123", RoleUser)
		if err != nil {
			t.Fatal(err)
		}
		root, err := store.CreateUser(ctx, "root", "password-123", RoleAdmin)
		if err != nil {
			t.Fatal(err)
		}

		// Empty listing returns a non-nil empty slice.
		members, err := store.ListProjectMembers(ctx, projA.ID)
		if err != nil || members == nil || len(members) != 0 {
			t.Fatalf("empty ListProjectMembers = (%#v, %v), want non-nil empty slice", members, err)
		}
		if _, err := store.ListProjectMembers(ctx, 999999); !IsNotFound(err) {
			t.Fatalf("missing project ListProjectMembers err = %v, want IsNotFound", err)
		}
		if _, err := store.GetProjectMember(ctx, projA.ID, alice.ID); !IsNotFound(err) {
			t.Fatalf("missing member GetProjectMember err = %v, want IsNotFound", err)
		}

		// Create viewer membership then upgrade to member.
		created, err := store.UpsertProjectMember(ctx, projA.ID, alice.ID, ProjectRoleViewer)
		if err != nil {
			t.Fatal(err)
		}
		if created.ProjectID != projA.ID || created.UserID != alice.ID ||
			created.Username != "alice" || created.DisplayName != "Alice" ||
			created.Email != "alice@example.com" || created.Role != ProjectRoleViewer ||
			created.CreatedAt.IsZero() || created.UpdatedAt.IsZero() {
			t.Fatalf("created member = %#v", created)
		}

		got, err := store.GetProjectMember(ctx, projA.ID, alice.ID)
		if err != nil || got.ID != created.ID || got.Role != ProjectRoleViewer {
			t.Fatalf("GetProjectMember = (%#v, %v)", got, err)
		}

		time.Sleep(5 * time.Millisecond)
		updated, err := store.UpsertProjectMember(ctx, projA.ID, alice.ID, ProjectRoleMember)
		if err != nil {
			t.Fatal(err)
		}
		if updated.ID != created.ID || updated.Role != ProjectRoleMember ||
			!updated.CreatedAt.Equal(created.CreatedAt) || updated.UpdatedAt.Before(created.UpdatedAt) {
			t.Fatalf("updated member = %#v (created = %#v)", updated, created)
		}

		if _, err := store.UpsertProjectMember(ctx, projA.ID, bob.ID, ProjectRoleViewer); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertProjectMember(ctx, projB.ID, alice.ID, ProjectRoleViewer); err != nil {
			t.Fatal(err)
		}

		membersA, err := store.ListProjectMembers(ctx, projA.ID)
		if err != nil || len(membersA) != 2 ||
			membersA[0].UserID != alice.ID || membersA[0].Role != ProjectRoleMember ||
			membersA[1].UserID != bob.ID || membersA[1].Role != ProjectRoleViewer {
			t.Fatalf("ListProjectMembers(projA) = (%#v, %v)", membersA, err)
		}

		aliceMemberships, err := store.ListUserProjectMemberships(ctx, alice.ID)
		if err != nil || len(aliceMemberships) != 2 ||
			aliceMemberships[0].ProjectID != projA.ID || aliceMemberships[0].Role != ProjectRoleMember ||
			aliceMemberships[1].ProjectID != projB.ID || aliceMemberships[1].Role != ProjectRoleViewer {
			t.Fatalf("ListUserProjectMemberships(alice) = (%#v, %v)", aliceMemberships, err)
		}

		// Validation and sentinel error hygiene.
		for _, tc := range []struct {
			name      string
			projectID int
			userID    int
			role      string
			wantCheck func(error) bool
		}{
			{"invalid role admin", projA.ID, alice.ID, RoleAdmin, IsInvalidArgument},
			{"invalid role empty", projA.ID, alice.ID, "", IsInvalidArgument},
			{"non-positive projectID", 0, alice.ID, ProjectRoleViewer, IsInvalidArgument},
			{"non-positive userID", projA.ID, 0, ProjectRoleViewer, IsInvalidArgument},
			{"global admin rejected", projA.ID, root.ID, ProjectRoleMember, IsInvalidArgument},
			{"missing project", 999999, alice.ID, ProjectRoleViewer, IsNotFound},
			{"missing user", projA.ID, 999999, ProjectRoleViewer, IsNotFound},
		} {
			_, err := store.UpsertProjectMember(ctx, tc.projectID, tc.userID, tc.role)
			if err == nil || !tc.wantCheck(err) {
				t.Fatalf("%s: err = %v", tc.name, err)
			}
			assertNoRawDBErrorLeaked(t, err)
		}

		if err := store.DeleteProjectMember(ctx, projA.ID, alice.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.GetProjectMember(ctx, projA.ID, alice.ID); !IsNotFound(err) {
			t.Fatalf("deleted GetProjectMember err = %v, want IsNotFound", err)
		}
		if err := store.DeleteProjectMember(ctx, projA.ID, alice.ID); !IsNotFound(err) {
			t.Fatalf("repeat DeleteProjectMember err = %v, want IsNotFound", err)
		}
	})
}

func TestScopedUserAPITokenLifecycleAndFailClosedDeletion(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		projA, err := store.CreateProject(ctx, "Alpha", "alpha")
		if err != nil {
			t.Fatal(err)
		}
		projB, err := store.CreateProject(ctx, "Beta", "beta")
		if err != nil {
			t.Fatal(err)
		}
		u, err := store.CreateUser(ctx, "scoped-owner", "password-123", RoleUser)
		if err != nil {
			t.Fatal(err)
		}

		// Legacy CreateUserAPIToken delegates with all_accessible.
		allInfo, allSecret, err := store.CreateUserAPIToken(ctx, u.ID, "all-cli")
		if err != nil {
			t.Fatal(err)
		}
		if allInfo.ProjectScope != TokenScopeAllAccessible || allInfo.ProjectIDs == nil ||
			len(allInfo.ProjectIDs) != 0 {
			t.Fatalf("allInfo = %#v", allInfo)
		}

		// Scoped token deduplicates and sorts project IDs atomically.
		scopedInfo, scopedSecret, err := store.CreateScopedUserAPIToken(
			ctx,
			u.ID,
			"scoped-cli",
			TokenScopeSelectedProjects,
			[]int{projB.ID, projA.ID, projB.ID},
		)
		if err != nil {
			t.Fatal(err)
		}
		wantIDs := []int{projA.ID, projB.ID}
		if scopedInfo.ProjectScope != TokenScopeSelectedProjects || !reflect.DeepEqual(scopedInfo.ProjectIDs, wantIDs) {
			t.Fatalf("scopedInfo = %#v, want ProjectIDs=%v", scopedInfo, wantIDs)
		}

		// AuthenticateScopedUserAPIToken returns current scope and bound project IDs.
		authAll, err := store.AuthenticateScopedUserAPIToken(ctx, allSecret)
		if err != nil || authAll.TokenID != allInfo.ID ||
			authAll.ProjectScope != TokenScopeAllAccessible || len(authAll.ProjectIDs) != 0 {
			t.Fatalf("authAll = (%#v, %v)", authAll, err)
		}
		authScoped, err := store.AuthenticateScopedUserAPIToken(ctx, scopedSecret)
		if err != nil || authScoped.TokenID != scopedInfo.ID ||
			authScoped.ProjectScope != TokenScopeSelectedProjects ||
			!reflect.DeepEqual(authScoped.ProjectIDs, wantIDs) {
			t.Fatalf("authScoped = (%#v, %v)", authScoped, err)
		}

		listed, err := store.ListUserAPITokens(ctx, u.ID)
		if err != nil || len(listed) != 2 ||
			listed[0].ProjectScope != TokenScopeAllAccessible || len(listed[0].ProjectIDs) != 0 ||
			listed[1].ProjectScope != TokenScopeSelectedProjects || !reflect.DeepEqual(listed[1].ProjectIDs, wantIDs) {
			t.Fatalf("ListUserAPITokens = (%#v, %v)", listed, err)
		}

		// Validation errors reject cleanly and never persist partial token rows.
		for _, tc := range []struct {
			name      string
			userID    int
			tokenName string
			scope     string
			ids       []int
			wantCheck func(error) bool
		}{
			{"empty scope", u.ID, "bad", "", nil, IsInvalidArgument},
			{"unknown scope", u.ID, "bad", "custom", nil, IsInvalidArgument},
			{"empty name", u.ID, "   ", TokenScopeAllAccessible, nil, IsInvalidArgument},
			{"all_accessible with ids", u.ID, "bad", TokenScopeAllAccessible, []int{projA.ID}, IsInvalidArgument},
			{"selected_projects empty", u.ID, "bad", TokenScopeSelectedProjects, nil, IsInvalidArgument},
			{"selected_projects zero id", u.ID, "bad", TokenScopeSelectedProjects, []int{projA.ID, 0}, IsInvalidArgument},
			{"missing user", 999999, "bad", TokenScopeAllAccessible, nil, IsNotFound},
			{"missing project", u.ID, "bad", TokenScopeSelectedProjects, []int{projA.ID, 999999}, IsNotFound},
		} {
			_, _, err := store.CreateScopedUserAPIToken(ctx, tc.userID, tc.tokenName, tc.scope, tc.ids)
			if err == nil || !tc.wantCheck(err) {
				t.Fatalf("%s: err = %v", tc.name, err)
			}
			assertNoRawDBErrorLeaked(t, err)
		}
		listedAfterFailures, err := store.ListUserAPITokens(ctx, u.ID)
		if err != nil || len(listedAfterFailures) != 2 {
			t.Fatalf("failed CreateScopedUserAPIToken modified token count: %#v, err=%v", listedAfterFailures, err)
		}

		// Grant membership on both projects, then delete projA and projB sequentially.
		if _, err := store.UpsertProjectMember(ctx, projA.ID, u.ID, ProjectRoleMember); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertProjectMember(ctx, projB.ID, u.ID, ProjectRoleViewer); err != nil {
			t.Fatal(err)
		}
		if err := store.DeleteProject(ctx, projA.ID); err != nil {
			t.Fatal(err)
		}
		authAfterA, err := store.AuthenticateScopedUserAPIToken(ctx, scopedSecret)
		if err != nil || authAfterA.ProjectScope != TokenScopeSelectedProjects ||
			!reflect.DeepEqual(authAfterA.ProjectIDs, []int{projB.ID}) {
			t.Fatalf("after deleting projA: auth = (%#v, %v)", authAfterA, err)
		}
		if memberships, err := store.ListUserProjectMemberships(ctx, u.ID); err != nil || len(memberships) != 1 ||
			memberships[0].ProjectID != projB.ID {
			t.Fatalf("DeleteProject left projA membership behind: %#v, err=%v", memberships, err)
		}

		// Deleting the last bound project keeps project_scope == "selected_projects" with 0 ProjectIDs (fail-closed!).
		if err := store.DeleteProject(ctx, projB.ID); err != nil {
			t.Fatal(err)
		}
		authAfterAll, err := store.AuthenticateScopedUserAPIToken(ctx, scopedSecret)
		if err != nil {
			t.Fatalf("token stopped authenticating after bound project deletion: %v", err)
		}
		if authAfterAll.ProjectScope != TokenScopeSelectedProjects ||
			authAfterAll.ProjectIDs == nil || len(authAfterAll.ProjectIDs) != 0 {
			t.Fatalf("fail-closed invariant violated after deleting all bound projects: %#v", authAfterAll)
		}
		listedAfterAll, err := store.ListUserAPITokens(ctx, u.ID)
		if err != nil || len(listedAfterAll) != 2 ||
			listedAfterAll[1].ProjectScope != TokenScopeSelectedProjects ||
			listedAfterAll[1].ProjectIDs == nil || len(listedAfterAll[1].ProjectIDs) != 0 {
			t.Fatalf("ListUserAPITokens after deleting all bound projects = (%#v, %v)", listedAfterAll, err)
		}
	})
}

func TestPromoteToAdminClearsProjectMembersAndDeleteUserCleansDependents(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		proj, err := store.CreateProject(ctx, "Target", "target")
		if err != nil {
			t.Fatal(err)
		}
		soleAdmin, err := store.CreateUser(ctx, "sole-admin", "password-123", RoleAdmin)
		if err != nil {
			t.Fatal(err)
		}
		alice, err := store.CreateUser(ctx, "alice-promote", "password-123", RoleUser)
		if err != nil {
			t.Fatal(err)
		}
		bob, err := store.CreateUser(ctx, "bob-promote", "password-123", RoleUser)
		if err != nil {
			t.Fatal(err)
		}
		charlie, err := store.CreateUser(ctx, "charlie-delete", "password-123", RoleUser)
		if err != nil {
			t.Fatal(err)
		}

		for _, uid := range []int{alice.ID, bob.ID, charlie.ID} {
			if _, err := store.UpsertProjectMember(ctx, proj.ID, uid, ProjectRoleMember); err != nil {
				t.Fatal(err)
			}
		}

		// Demoting the sole admin to user must be rejected.
		if _, err := store.UpdateManagedUser(ctx, ManagedUserUpdate{
			ID: soleAdmin.ID, Role: RoleUser,
		}); !IsLastAdminProtected(err) {
			t.Fatalf("demote sole admin to user err=%v, want ErrLastAdminProtected", err)
		}

		// Promoting via UpdateUser clears existing project_members.
		if _, err := store.UpdateUser(ctx, alice.ID, "", "", RoleAdmin); err != nil {
			t.Fatal(err)
		}
		if memberships, err := store.ListUserProjectMemberships(ctx, alice.ID); err != nil || len(memberships) != 0 {
			t.Fatalf("UpdateUser promotion left memberships: %#v, err=%v", memberships, err)
		}

		// Promoting via UpdateManagedUser clears existing project_members.
		if _, err := store.UpdateManagedUser(ctx, ManagedUserUpdate{ID: bob.ID, Role: RoleAdmin}); err != nil {
			t.Fatal(err)
		}
		if memberships, err := store.ListUserProjectMemberships(ctx, bob.ID); err != nil || len(memberships) != 0 {
			t.Fatalf("UpdateManagedUser promotion left memberships: %#v, err=%v", memberships, err)
		}

		// Demoting admin -> user revokes sessions.
		now := time.Now().UTC()
		if err := store.CreateAccountSession(ctx, AccountSession{
			Token: "lss_bob-session", UserID: bob.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpdateManagedUser(ctx, ManagedUserUpdate{ID: bob.ID, Role: RoleUser}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.AuthenticateAccountSession(ctx, "lss_bob-session", now); !IsNotFound(err) {
			t.Fatalf("demoted admin->user session survived: err=%v", err)
		}

		// DeleteUser cleans project_members, user_api_tokens, user_api_token_projects, and sessions.
		_, charlieToken, err := store.CreateScopedUserAPIToken(
			ctx,
			charlie.ID,
			"charlie-scoped",
			TokenScopeSelectedProjects,
			[]int{proj.ID},
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CreateAccountSession(ctx, AccountSession{
			Token: "lss_charlie-session", UserID: charlie.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.DeleteUser(ctx, charlie.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.GetUser(ctx, charlie.ID); !IsNotFound(err) {
			t.Fatalf("deleted user lookup err=%v", err)
		}
		if _, err := store.AuthenticateScopedUserAPIToken(
			ctx,
			charlieToken,
		); !errors.Is(err, ErrInvalidUserAPIToken) {
			t.Fatalf("deleted user token still authenticated: %v", err)
		}
		for table, query := range map[string]string{
			"project_members":         `SELECT COUNT(*) FROM project_members WHERE user_id = ?`,
			"user_api_tokens":         `SELECT COUNT(*) FROM user_api_tokens WHERE user_id = ?`,
			"sessions":                `SELECT COUNT(*) FROM sessions WHERE user_id = ?`,
			"user_api_token_projects": `SELECT COUNT(*) FROM user_api_token_projects WHERE token_id NOT IN (SELECT id FROM user_api_tokens)`,
		} {
			var count int
			var scanErr error
			if table == "user_api_token_projects" {
				scanErr = store.db.QueryRowContext(ctx, query).Scan(&count)
			} else {
				scanErr = store.db.QueryRowContext(ctx, bind(store.dialect, query), charlie.ID).Scan(&count)
			}
			if scanErr != nil || count != 0 {
				t.Fatalf("DeleteUser left rows in %s: count=%d err=%v", table, count, scanErr)
			}
		}
	})
}

func assertNoRawDBErrorLeaked(t *testing.T, err error) {
	t.Helper()
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{"sqlite", "sqlstate", "pq:", "entgo.io", "constraint failed", "notfounderror"} {
		if strings.Contains(msg, needle) {
			t.Fatalf("error leaked raw DB detail (%q): %v", needle, err)
		}
	}
}
