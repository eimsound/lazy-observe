package meta

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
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
			created.CreatedAt.IsZero() || created.UpdatedAt.IsZero() ||
			created.CreatedAt.Location() != time.UTC || created.UpdatedAt.Location() != time.UTC {
			t.Fatalf("created member = %#v", created)
		}

		got, err := store.GetProjectMember(ctx, projA.ID, alice.ID)
		if err != nil || got.ID != created.ID || got.Role != ProjectRoleViewer ||
			!got.CreatedAt.Equal(created.CreatedAt) || !got.UpdatedAt.Equal(created.UpdatedAt) ||
			got.CreatedAt.Location() != time.UTC || got.UpdatedAt.Location() != time.UTC {
			t.Fatalf("GetProjectMember = (%#v, %v) (created = %#v)", got, err, created)
		}

		time.Sleep(5 * time.Millisecond)
		updated, err := store.UpsertProjectMember(ctx, projA.ID, alice.ID, ProjectRoleMember)
		if err != nil {
			t.Fatal(err)
		}
		if updated.ID != created.ID || updated.Role != ProjectRoleMember ||
			!updated.CreatedAt.Equal(created.CreatedAt) || updated.UpdatedAt.Before(created.UpdatedAt) ||
			updated.CreatedAt.Location() != time.UTC || updated.UpdatedAt.Location() != time.UTC {
			t.Fatalf("updated member = %#v (created = %#v)", updated, created)
		}

		gotAfterUpdate, err := store.GetProjectMember(ctx, projA.ID, alice.ID)
		if err != nil || gotAfterUpdate.ID != updated.ID || gotAfterUpdate.Role != ProjectRoleMember ||
			!gotAfterUpdate.CreatedAt.Equal(updated.CreatedAt) || !gotAfterUpdate.UpdatedAt.Equal(updated.UpdatedAt) ||
			gotAfterUpdate.CreatedAt.Location() != time.UTC || gotAfterUpdate.UpdatedAt.Location() != time.UTC {
			t.Fatalf("GetProjectMember after update = (%#v, %v) (updated = %#v)", gotAfterUpdate, err, updated)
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

func TestProjectMemberAdminRoleCoordination(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		proj, err := store.CreateProject(ctx, "Coordination", "coordination")
		if err != nil {
			t.Fatal(err)
		}
		// Keep an anchor admin so last-admin protection never blocks demoting test admins.
		if _, err := store.CreateUser(ctx, "coord-anchor-admin", "password-123", RoleAdmin); err != nil {
			t.Fatal(err)
		}

		// Defensive cleanup on demotion (both UpdateUser and UpdateManagedUser).
		demoteViaUser, err := store.CreateUser(ctx, "coord-demote-user", "password-123", RoleAdmin)
		if err != nil {
			t.Fatal(err)
		}
		demoteViaManaged, err := store.CreateUser(ctx, "coord-demote-managed", "password-123", RoleAdmin)
		if err != nil {
			t.Fatal(err)
		}
		for _, uid := range []int{demoteViaUser.ID, demoteViaManaged.ID} {
			if _, execErr := store.db.ExecContext(
				ctx,
				bind(
					store.dialect,
					`INSERT INTO project_members (project_id, user_id, role, created_at, updated_at) VALUES (?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
				),
				proj.ID,
				uid,
				ProjectRoleViewer,
			); execErr != nil {
				t.Fatalf("seed stray project_members row for user %d: %v", uid, execErr)
			}
		}
		if _, err := store.UpdateUser(ctx, demoteViaUser.ID, "", "", RoleUser); err != nil {
			t.Fatalf("UpdateUser demote err = %v", err)
		}
		if _, err := store.UpdateManagedUser(ctx, ManagedUserUpdate{
			ID:   demoteViaManaged.ID,
			Role: RoleUser,
		}); err != nil {
			t.Fatalf("UpdateManagedUser demote err = %v", err)
		}
		for _, uid := range []int{demoteViaUser.ID, demoteViaManaged.ID} {
			assertUserHasNoProjectMembers(t, store, uid)
		}

		// Concurrent UpsertProjectMember vs promotion to admin (UpdateUser & UpdateManagedUser).
		for i := range 12 {
			u, err := store.CreateUser(ctx, fmt.Sprintf("coord-race-promote-%d", i), "password-123", RoleUser)
			if err != nil {
				t.Fatal(err)
			}
			start := make(chan struct{})
			var wg sync.WaitGroup
			var upsertErrA, upsertErrB, promoteErr error

			wg.Add(3)
			go func() {
				defer wg.Done()
				<-start
				_, upsertErrA = store.UpsertProjectMember(ctx, proj.ID, u.ID, ProjectRoleMember)
			}()
			go func() {
				defer wg.Done()
				<-start
				_, upsertErrB = store.UpsertProjectMember(ctx, proj.ID, u.ID, ProjectRoleViewer)
			}()
			go func() {
				defer wg.Done()
				<-start
				if i%2 == 0 {
					_, promoteErr = store.UpdateUser(ctx, u.ID, "", "", RoleAdmin)
				} else {
					_, promoteErr = store.UpdateManagedUser(ctx, ManagedUserUpdate{ID: u.ID, Role: RoleAdmin})
				}
			}()
			close(start)
			wg.Wait()

			if promoteErr != nil {
				t.Fatalf("iteration %d promote err = %v", i, promoteErr)
			}
			for _, uErr := range []error{upsertErrA, upsertErrB} {
				if uErr != nil && !IsInvalidArgument(uErr) {
					t.Fatalf("iteration %d unexpected upsert err = %v", i, uErr)
				}
			}
			gotUser, err := store.GetUser(ctx, u.ID)
			if err != nil || gotUser.Role != RoleAdmin {
				t.Fatalf("iteration %d user = (%#v, %v), want role=%s", i, gotUser, err, RoleAdmin)
			}
			assertUserHasNoProjectMembers(t, store, u.ID)
			if _, err := store.GetProjectMember(ctx, proj.ID, u.ID); !IsNotFound(err) {
				t.Fatalf("iteration %d GetProjectMember err = %v, want IsNotFound", i, err)
			}
		}

		// Concurrent UpsertProjectMember vs demotion from admin (UpdateUser & UpdateManagedUser).
		for i := range 8 {
			u, err := store.CreateUser(ctx, fmt.Sprintf("coord-race-demote-%d", i), "password-123", RoleAdmin)
			if err != nil {
				t.Fatal(err)
			}
			start := make(chan struct{})
			var wg sync.WaitGroup
			var upsertErr, demoteErr error

			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				_, upsertErr = store.UpsertProjectMember(ctx, proj.ID, u.ID, ProjectRoleViewer)
			}()
			go func() {
				defer wg.Done()
				<-start
				if i%2 == 0 {
					_, demoteErr = store.UpdateUser(ctx, u.ID, "", "", RoleUser)
				} else {
					_, demoteErr = store.UpdateManagedUser(ctx, ManagedUserUpdate{ID: u.ID, Role: RoleUser})
				}
			}()
			close(start)
			wg.Wait()

			if demoteErr != nil {
				t.Fatalf("iteration %d demote err = %v", i, demoteErr)
			}
			switch {
			case IsInvalidArgument(upsertErr):
				assertUserHasNoProjectMembers(t, store, u.ID)
			case upsertErr == nil:
				memberships, listErr := store.ListUserProjectMemberships(ctx, u.ID)
				if listErr != nil || len(memberships) != 1 || memberships[0].Role != ProjectRoleViewer {
					t.Fatalf("iteration %d memberships = (%#v, %v), want 1 viewer row", i, memberships, listErr)
				}
			default:
				t.Fatalf("iteration %d unexpected upsert err = %v", i, upsertErr)
			}
		}

		// Deterministic PostgreSQL advisory-lock serialization proof for every coordinated path.
		if store.dialect == dialect.Postgres {
			lockUser, err := store.CreateUser(ctx, "coord-pg-lock-user", "password-123", RoleUser)
			if err != nil {
				t.Fatal(err)
			}
			assertBlocksUntilAdminLockReleased(t, store, "UpsertProjectMember", func() error {
				_, upsertErr := store.UpsertProjectMember(ctx, proj.ID, lockUser.ID, ProjectRoleViewer)
				return upsertErr
			})
			assertBlocksUntilAdminLockReleased(t, store, "UpdateUser promote", func() error {
				_, updateErr := store.UpdateUser(ctx, lockUser.ID, "", "", RoleAdmin)
				return updateErr
			})
			assertBlocksUntilAdminLockReleased(t, store, "UpdateUser demote", func() error {
				_, updateErr := store.UpdateUser(ctx, lockUser.ID, "", "", RoleUser)
				return updateErr
			})
			assertBlocksUntilAdminLockReleased(t, store, "UpdateManagedUser promote", func() error {
				_, updateErr := store.UpdateManagedUser(ctx, ManagedUserUpdate{ID: lockUser.ID, Role: RoleAdmin})
				return updateErr
			})
			assertBlocksUntilAdminLockReleased(t, store, "UpdateManagedUser demote", func() error {
				_, updateErr := store.UpdateManagedUser(ctx, ManagedUserUpdate{ID: lockUser.ID, Role: RoleUser})
				return updateErr
			})
			assertUserHasNoProjectMembers(t, store, lockUser.ID)
			assertBlocksUntilAdminLockReleased(t, store, "DeleteUser", func() error {
				return store.DeleteUser(ctx, lockUser.ID)
			})
			if _, err := store.GetUser(ctx, lockUser.ID); !IsNotFound(err) {
				t.Fatalf("lockUser still exists after DeleteUser: err=%v", err)
			}
		}
	})
}

func assertUserHasNoProjectMembers(t *testing.T, store *Store, userID int) {
	t.Helper()
	ctx := context.Background()
	memberships, err := store.ListUserProjectMemberships(ctx, userID)
	if err != nil || len(memberships) != 0 {
		t.Fatalf("ListUserProjectMemberships(%d) = (%#v, %v), want empty", userID, memberships, err)
	}
	var count int
	if err := store.db.QueryRowContext(
		ctx,
		bind(store.dialect, `SELECT COUNT(*) FROM project_members WHERE user_id = ?`),
		userID,
	).Scan(&count); err != nil || count != 0 {
		t.Fatalf("raw project_members count for user %d = (%d, %v), want 0", userID, count, err)
	}
}

func assertBlocksUntilAdminLockReleased(t *testing.T, store *Store, opName string, fn func() error) {
	t.Helper()
	ctx := context.Background()
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("%s: begin admin-role lock tx: %v", opName, err)
	}
	released := false
	defer func() {
		if !released {
			_ = tx.Rollback()
		}
	}()
	if _, err := tx.ExecContext(
		ctx,
		`SELECT pg_advisory_xact_lock($1, $2)`,
		adminRoleAdvisoryLockNamespace,
		0,
	); err != nil {
		t.Fatalf("%s: acquire admin-role lock: %v", opName, err)
	}

	done := make(chan error, 1)
	go func() {
		done <- fn()
	}()

	select {
	case opErr := <-done:
		t.Fatalf("%s completed while admin-role advisory lock was held (err=%v)", opName, opErr)
	case <-time.After(60 * time.Millisecond):
	}

	released = true
	if err := tx.Rollback(); err != nil {
		t.Fatalf("%s: release admin-role lock: %v", opName, err)
	}

	select {
	case opErr := <-done:
		if opErr != nil {
			t.Fatalf("%s returned error after lock release: %v", opName, opErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("%s timed out after admin-role lock release", opName)
	}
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

func TestPostgresAdminCoordinationSingleConnectionPool(t *testing.T) {
	if os.Getenv("LO_TEST_PG") != "1" {
		t.Skip("set LO_TEST_PG=1 to run PostgreSQL metadata tests")
	}
	ctx := context.Background()
	dbURL := newPostgresTestDatabase(t)
	store, err := OpenStoreWithOptions(ctx, dbURL, OpenOptions{
		MaxOpenConns:         1,
		MaxIdleConns:         1,
		MigrationLockTimeout: 150 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	proj, err := store.CreateProject(ctx, "SinglePool", "single-pool")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateUser(ctx, "single-pool-anchor-admin", "password-123", RoleAdmin); err != nil {
		t.Fatal(err)
	}
	target, err := store.CreateUser(ctx, "single-pool-target", "password-123", RoleUser)
	if err != nil {
		t.Fatal(err)
	}

	opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if _, err := store.UpsertProjectMember(opCtx, proj.ID, target.ID, ProjectRoleViewer); err != nil {
		t.Fatalf("UpsertProjectMember with MaxOpenConns=1: %v", err)
	}
	if _, err := store.UpdateUser(opCtx, target.ID, "", "", RoleAdmin); err != nil {
		t.Fatalf("UpdateUser promote with MaxOpenConns=1: %v", err)
	}
	if _, err := store.UpdateManagedUser(opCtx, ManagedUserUpdate{
		ID:   target.ID,
		Role: RoleUser,
	}); err != nil {
		t.Fatalf("UpdateManagedUser demote with MaxOpenConns=1: %v", err)
	}
	if _, err := store.UpdateManagedUser(opCtx, ManagedUserUpdate{
		ID:   target.ID,
		Role: RoleAdmin,
	}); err != nil {
		t.Fatalf("UpdateManagedUser promote with MaxOpenConns=1: %v", err)
	}
	if _, err := store.UpdateUser(opCtx, target.ID, "", "", RoleUser); err != nil {
		t.Fatalf("UpdateUser demote with MaxOpenConns=1: %v", err)
	}
	if err := store.DeleteUser(opCtx, target.ID); err != nil {
		t.Fatalf("DeleteUser with MaxOpenConns=1: %v", err)
	}

	// Concurrent coordinated mutations must serialize cleanly on a single-connection pool.
	memberA, err := store.CreateUser(opCtx, "single-pool-conc-a", "password-123", RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	memberB, err := store.CreateUser(opCtx, "single-pool-conc-b", "password-123", RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	memberC, err := store.CreateUser(opCtx, "single-pool-conc-c", "password-123", RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	memberD, err := store.CreateUser(opCtx, "single-pool-conc-d", "password-123", RoleUser)
	if err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 4)
	wg.Add(4)
	go func() {
		defer wg.Done()
		<-start
		_, errs[0] = store.UpsertProjectMember(opCtx, proj.ID, memberA.ID, ProjectRoleMember)
	}()
	go func() {
		defer wg.Done()
		<-start
		_, errs[1] = store.UpdateUser(opCtx, memberB.ID, "", "", RoleAdmin)
	}()
	go func() {
		defer wg.Done()
		<-start
		_, errs[2] = store.UpdateManagedUser(opCtx, ManagedUserUpdate{ID: memberC.ID, Role: RoleAdmin})
	}()
	go func() {
		defer wg.Done()
		<-start
		errs[3] = store.DeleteUser(opCtx, memberD.ID)
	}()
	close(start)
	wg.Wait()
	for i, opErr := range errs {
		if opErr != nil {
			t.Fatalf("concurrent MaxOpenConns=1 op[%d] err = %v", i, opErr)
		}
	}

	// Lock wait timeout must roll back cleanly without breaking or leaking the sole connection.
	extDB, err := sql.Open("pgx", dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer extDB.Close()
	extTx, err := extDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	extReleased := false
	defer func() {
		if !extReleased {
			_ = extTx.Rollback()
		}
	}()
	if _, err := extTx.ExecContext(
		ctx,
		`SELECT pg_advisory_xact_lock($1, $2)`,
		adminRoleAdvisoryLockNamespace,
		0,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertProjectMember(opCtx, proj.ID, memberA.ID, ProjectRoleViewer); !errors.Is(
		err,
		context.DeadlineExceeded,
	) {
		t.Fatalf("locked UpsertProjectMember err = %v, want context.DeadlineExceeded", err)
	}
	extReleased = true
	if err := extTx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertProjectMember(opCtx, proj.ID, memberA.ID, ProjectRoleViewer); err != nil {
		t.Fatalf("UpsertProjectMember after lock timeout recovery err = %v", err)
	}
}

func TestConcurrentLastAdminProtection(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		scenarios := []struct {
			name string
			opB  func(int) error
		}{
			{
				name: "UpdateUser vs UpdateUser",
				opB: func(id int) error {
					_, err := store.UpdateUser(ctx, id, "", "", RoleUser)
					return err
				},
			},
			{
				name: "UpdateUser vs DeleteUser",
				opB: func(id int) error {
					return store.DeleteUser(ctx, id)
				},
			},
		}

		for _, sc := range scenarios {
			for i := range 6 {
				adminA, err := store.CreateUser(
					ctx,
					fmt.Sprintf("race-%s-a-%d", sc.name, i),
					"password-123",
					RoleAdmin,
				)
				if err != nil {
					t.Fatal(err)
				}
				adminB, err := store.CreateUser(
					ctx,
					fmt.Sprintf("race-%s-b-%d", sc.name, i),
					"password-123",
					RoleAdmin,
				)
				if err != nil {
					t.Fatal(err)
				}

				start := make(chan struct{})
				var wg sync.WaitGroup
				var errA, errB error
				wg.Add(2)
				go func() {
					defer wg.Done()
					<-start
					_, errA = store.UpdateUser(ctx, adminA.ID, "", "", RoleUser)
				}()
				go func() {
					defer wg.Done()
					<-start
					errB = sc.opB(adminB.ID)
				}()
				close(start)
				wg.Wait()

				assertExactlyOneLastAdminProtected(t, i, sc.name, errA, errB)
				if adminCount := countGlobalAdmins(t, store); adminCount != 1 {
					t.Fatalf("iteration %d %s left %d admins, want 1", i, sc.name, adminCount)
				}
				cleanUsersForRaceRound(t, store)
			}
		}
	})
}

func assertExactlyOneLastAdminProtected(t *testing.T, iter int, label string, errA, errB error) {
	t.Helper()
	switch {
	case errA == nil && IsLastAdminProtected(errB):
	case errB == nil && IsLastAdminProtected(errA):
	default:
		t.Fatalf(
			"iteration %d %s: errA=%v, errB=%v; want one nil and one ErrLastAdminProtected",
			iter,
			label,
			errA,
			errB,
		)
	}
}

func countGlobalAdmins(t *testing.T, store *Store) int {
	t.Helper()
	var count int
	if err := store.db.QueryRowContext(
		context.Background(),
		bind(store.dialect, `SELECT COUNT(*) FROM users WHERE role = ?`),
		RoleAdmin,
	).Scan(&count); err != nil {
		t.Fatalf("count global admins: %v", err)
	}
	return count
}

func cleanUsersForRaceRound(t *testing.T, store *Store) {
	t.Helper()
	if _, err := store.db.ExecContext(context.Background(), `DELETE FROM users`); err != nil {
		t.Fatalf("clean users between race iterations: %v", err)
	}
}
