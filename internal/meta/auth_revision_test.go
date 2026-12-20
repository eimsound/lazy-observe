package meta

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestStoreAuthRevisionAdvancementTable(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()

		assertBumped := func(t *testing.T, label string, wantAdvance bool, fn func(t *testing.T)) {
			t.Helper()
			memBefore := store.Revision()
			dbBefore, err := store.AuthRevision(ctx)
			if err != nil {
				t.Fatalf("%s: AuthRevision before: %v", label, err)
			}
			fn(t)
			memAfter := store.Revision()
			dbAfter, err := store.AuthRevision(ctx)
			if err != nil {
				t.Fatalf("%s: AuthRevision after: %v", label, err)
			}
			if wantAdvance {
				if memAfter <= memBefore {
					t.Fatalf("%s: in-memory Revision did not advance (%d -> %d)", label, memBefore, memAfter)
				}
				if dbAfter <= dbBefore {
					t.Fatalf("%s: database AuthRevision did not advance (%d -> %d)", label, dbBefore, dbAfter)
				}
			} else {
				if memAfter != memBefore {
					t.Fatalf("%s: in-memory Revision unexpectedly advanced (%d -> %d)", label, memBefore, memAfter)
				}
				if dbAfter != dbBefore {
					t.Fatalf("%s: database AuthRevision unexpectedly advanced (%d -> %d)", label, dbBefore, dbAfter)
				}
			}
		}

		// Seed users, projects, tokens, and sessions used by the table cases.
		adminUser, err := store.CreateUser(ctx, "rev-admin", "password-123", RoleAdmin)
		if err != nil {
			t.Fatal(err)
		}
		secondAdmin, err := store.CreateUser(ctx, "rev-admin-2", "password-123", RoleAdmin)
		if err != nil {
			t.Fatal(err)
		}
		memberUser, err := store.CreateUser(ctx, "rev-member", "password-123", RoleUser)
		if err != nil {
			t.Fatal(err)
		}
		deleteUser, err := store.CreateUser(ctx, "rev-delete", "password-123", RoleUser)
		if err != nil {
			t.Fatal(err)
		}

		var (
			projA            *Project
			projDel          *Project
			projTokValue     string
			projTokInfo      ProjectAPITokenInfo
			uploadTokInfo    SourceMapUploadTokenInfo
			userTokInfo      UserAPITokenInfo
			sessDirect       = "lss_rev_direct_delete_token_0001"
			sessByRef        = "lss_rev_byref_delete_token_00002"
			sessKeep         = "lss_rev_keep_session_token_00003"
			sessOther        = "lss_rev_other_session_token_0004"
			sessExpired      = "lss_rev_expired_session_00000005"
			sessLazyExpired  = "lss_rev_lazy_expired_session_006"
			selfProjectInfo  ProjectInfo
			selfWebTokenVal  = "lo_" + strings.Repeat("a", 40)
			selfWebTokenVal2 = "lo_" + strings.Repeat("b", 40)
		)

		type caseSpec struct {
			name        string
			wantAdvance bool
			run         func(t *testing.T)
		}
		cases := []caseSpec{
			{
				name:        "CreateProject",
				wantAdvance: true,
				run: func(t *testing.T) {
					var err error
					projA, err = store.CreateProject(ctx, "Rev Project A", "rev-proj-a")
					if err != nil {
						t.Fatal(err)
					}
					projDel, err = store.CreateProject(ctx, "Rev Project Del", "rev-proj-del")
					if err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "UpdateProject",
				wantAdvance: true,
				run: func(t *testing.T) {
					if _, err := store.UpdateProject(ctx, projA.ID, "Rev Project A Renamed", ""); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "CreateNamedProjectAPIToken",
				wantAdvance: true,
				run: func(t *testing.T) {
					var err error
					projTokInfo, projTokValue, err = store.CreateNamedProjectAPIToken(ctx, projA.ID, "ingest-1")
					if err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "RevokeProjectAPIToken",
				wantAdvance: true,
				run: func(t *testing.T) {
					if err := store.RevokeProjectAPIToken(ctx, projTokValue); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "RevokeProjectAPITokenByID",
				wantAdvance: true,
				run: func(t *testing.T) {
					info2, _, err := store.CreateNamedProjectAPIToken(ctx, projA.ID, "ingest-2")
					if err != nil {
						t.Fatal(err)
					}
					_ = projTokInfo
					if err := store.RevokeProjectAPITokenByID(ctx, projA.ID, info2.ID); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "CreateSourceMapUploadToken",
				wantAdvance: true,
				run: func(t *testing.T) {
					var err error
					uploadTokInfo, _, err = store.CreateSourceMapUploadToken(ctx, projA.ID, "upload-1")
					if err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "RevokeSourceMapUploadTokenByID",
				wantAdvance: true,
				run: func(t *testing.T) {
					if err := store.RevokeSourceMapUploadTokenByID(ctx, projA.ID, uploadTokInfo.ID); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "CreateScopedUserAPIToken",
				wantAdvance: true,
				run: func(t *testing.T) {
					var err error
					userTokInfo, _, err = store.CreateScopedUserAPIToken(
						ctx,
						memberUser.ID,
						"scoped-tok",
						TokenScopeSelectedProjects,
						[]int{projA.ID},
					)
					if err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "RevokeUserAPITokenByID",
				wantAdvance: true,
				run: func(t *testing.T) {
					if err := store.RevokeUserAPITokenByID(ctx, memberUser.ID, userTokInfo.ID); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "CreateAccountSession_no_advance",
				wantAdvance: false,
				run: func(t *testing.T) {
					now := time.Now().UTC()
					for _, s := range []AccountSession{
						{Token: sessDirect, UserID: memberUser.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour)},
						{Token: sessByRef, UserID: memberUser.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour)},
						{Token: sessKeep, UserID: memberUser.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour)},
						{Token: sessOther, UserID: memberUser.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour)},
						{
							Token:     sessExpired,
							UserID:    adminUser.ID,
							CreatedAt: now.Add(-2 * time.Hour),
							ExpiresAt: now.Add(-time.Hour),
						},
						{
							Token:     sessLazyExpired,
							UserID:    adminUser.ID,
							CreatedAt: now.Add(-2 * time.Hour),
							ExpiresAt: now.Add(-time.Minute),
						},
					} {
						if err := store.CreateAccountSession(ctx, s); err != nil {
							t.Fatal(err)
						}
					}
				},
			},
			{
				name:        "DeleteAccountSession",
				wantAdvance: true,
				run: func(t *testing.T) {
					if err := store.DeleteAccountSession(ctx, sessDirect); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "DeleteAccountSessionByRef",
				wantAdvance: true,
				run: func(t *testing.T) {
					if err := store.DeleteAccountSessionByRef(
						ctx, memberUser.ID, accountSessionReference(sessByRef),
					); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "DeleteOtherAccountSessions",
				wantAdvance: true,
				run: func(t *testing.T) {
					if err := store.DeleteOtherAccountSessions(ctx, memberUser.ID, sessKeep); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "UpsertProjectMember_create",
				wantAdvance: true,
				run: func(t *testing.T) {
					if _, err := store.UpsertProjectMember(
						ctx,
						projA.ID,
						memberUser.ID,
						ProjectRoleViewer,
					); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "UpsertProjectMember_update",
				wantAdvance: true,
				run: func(t *testing.T) {
					if _, err := store.UpsertProjectMember(
						ctx,
						projA.ID,
						memberUser.ID,
						ProjectRoleMember,
					); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "DeleteProjectMember",
				wantAdvance: true,
				run: func(t *testing.T) {
					if err := store.DeleteProjectMember(ctx, projA.ID, memberUser.ID); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "UpdateUser_non_role_change",
				wantAdvance: true,
				run: func(t *testing.T) {
					if _, err := store.UpdateUser(ctx, memberUser.ID, "rev-member-renamed", "", ""); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "UpdateManagedUser_non_role_change",
				wantAdvance: true,
				run: func(t *testing.T) {
					if _, err := store.UpdateManagedUser(ctx, ManagedUserUpdate{
						ID:       memberUser.ID,
						Username: "rev-member-managed",
					}); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "UpdateManagedUser_role_demotion",
				wantAdvance: true,
				run: func(t *testing.T) {
					if _, err := store.UpdateManagedUser(ctx, ManagedUserUpdate{
						ID:   secondAdmin.ID,
						Role: RoleUser,
					}); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "ChangePassword",
				wantAdvance: true,
				run: func(t *testing.T) {
					if err := store.ChangePassword(ctx, memberUser.ID, "password-123", "new-password-456"); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "SetPasswordHash",
				wantAdvance: true,
				run: func(t *testing.T) {
					hash, err := HashPassword("cli-reset-password-789")
					if err != nil {
						t.Fatal(err)
					}
					if err := store.SetPasswordHash(ctx, adminUser.ID, hash, true); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "DeleteUser",
				wantAdvance: true,
				run: func(t *testing.T) {
					if err := store.DeleteUser(ctx, deleteUser.ID); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "DeleteProject",
				wantAdvance: true,
				run: func(t *testing.T) {
					if err := store.DeleteProject(ctx, projDel.ID); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "SelfMonitoring_revoke_and_reactivate",
				wantAdvance: true,
				run: func(t *testing.T) {
					var err error
					selfProjectInfo, _, err = store.BootstrapSelfMonitoring(ctx, selfWebTokenVal)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := store.BootstrapSelfMonitoringWebToken(
						ctx,
						selfProjectInfo.ID,
						selfWebTokenVal2,
					); err != nil {
						t.Fatal(err)
					}
					if err := store.RevokeSelfMonitoringWebTokens(ctx, selfProjectInfo.ID); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "MarkLogin_no_advance",
				wantAdvance: false,
				run: func(t *testing.T) {
					if err := store.MarkLogin(ctx, adminUser.ID); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:        "DeleteExpiredSessions_no_advance",
				wantAdvance: false,
				run: func(t *testing.T) {
					n, err := store.DeleteExpiredSessions(ctx, time.Now().UTC().Add(-30*time.Minute))
					if err != nil {
						t.Fatal(err)
					}
					if n != 1 {
						t.Fatalf("deleted expired sessions = %d, want 1", n)
					}
				},
			},
			{
				name:        "AuthenticateExpiredSessionLazyDelete_no_advance",
				wantAdvance: false,
				run: func(t *testing.T) {
					if _, _, err := store.AuthenticateAccountSessionWithExpiry(
						ctx, sessLazyExpired, time.Now().UTC(),
					); !IsInvalidCredentials(err) {
						t.Fatalf("expired session err = %v, want invalid credentials", err)
					}
				},
			},
			{
				name:        "UpdateUserProfile_no_advance",
				wantAdvance: false,
				run: func(t *testing.T) {
					dn := "Member Display"
					em := "rev-member@example.com"
					if _, err := store.UpdateUserProfile(ctx, memberUser.ID, &dn, &em); err != nil {
						t.Fatal(err)
					}
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				assertBumped(t, tc.name, tc.wantAdvance, tc.run)
			})
		}
	})
}

func TestDeleteAccountSessionRollsBackWhenAuthRevisionBumpFails(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		now := time.Now().UTC()

		user, err := store.CreateUser(ctx, "rollback-sess-user", "password-123", RoleUser)
		if err != nil {
			t.Fatal(err)
		}
		const tok = "lss_rollback_session_token_00001"
		if err := store.CreateAccountSession(ctx, AccountSession{
			Token:     tok,
			UserID:    user.ID,
			CreatedAt: now,
			ExpiresAt: now.Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		if gotUserID, err := store.AuthenticateAccountSession(ctx, tok, now); err != nil || gotUserID != user.ID {
			t.Fatalf("pre-delete AuthenticateAccountSession = (%d, %v), want (%d, nil)", gotUserID, err, user.ID)
		}

		// Dropping auth_cache_state forces bumpAuthRevisionTx to fail. Because the
		// revision bump executes inside the same transaction before Commit, the
		// session deletion must roll back so the session remains valid.
		if _, err := store.db.ExecContext(ctx, `DROP TABLE auth_cache_state`); err != nil {
			t.Fatalf("drop auth_cache_state: %v", err)
		}
		if err := store.DeleteAccountSession(ctx, tok); err == nil {
			t.Fatal("DeleteAccountSession succeeded despite missing auth_cache_state")
		}
		gotUserID, err := store.AuthenticateAccountSession(ctx, tok, now)
		if err != nil || gotUserID != user.ID {
			t.Fatalf(
				"DeleteAccountSession was not rolled back on bump failure: "+
					"AuthenticateAccountSession = (%d, %v), want (%d, nil)",
				gotUserID,
				err,
				user.ID,
			)
		}
	})
}
