package management

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/account"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/state"
)

func TestUserRoleTransitionsWithUserRoleAndAdminPromotion(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	manager, store := testManager(t)
	sessions := account.NewStateSessions(state.NewMemorySessionStore())
	manager.WithSessions(sessions)

	soleAdmin, _, err := manager.CreateUser(ctx, CreateUserInput{
		Username: "admin-root",
		Password: "password-123",
		Role:     meta.RoleAdmin,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, facts, err := manager.UpdateUser(ctx, UpdateUserInput{
		ID: soleAdmin.ID, Role: meta.RoleUser,
	}); !IsErrorKind(err, ErrorProtected) || facts.FailureReason != "protected_last_admin" {
		t.Fatalf("demote sole admin to user err=%v facts=%#v", err, facts)
	}

	u, _, err := manager.CreateUser(ctx, CreateUserInput{
		Username: "plain-user",
		Password: "password-123",
		Role:     meta.RoleUser,
	})
	if err != nil || u.Role != meta.RoleUser {
		t.Fatalf("CreateUser(user) = (%#v, %v)", u, err)
	}
	proj, _, err := manager.CreateProject(ctx, CreateProjectInput{Name: "App", Slug: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.UpsertProjectMember(ctx, UpsertProjectMemberInput{
		ProjectID: proj.ID,
		UserID:    u.ID,
		Role:      meta.ProjectRoleMember,
	}); err != nil {
		t.Fatal(err)
	}

	// Promoting user -> admin clears explicit project memberships.
	promoted, _, err := manager.UpdateUser(ctx, UpdateUserInput{ID: u.ID, Role: meta.RoleAdmin})
	if err != nil || promoted.Role != meta.RoleAdmin {
		t.Fatalf("promote to admin = (%#v, %v)", promoted, err)
	}
	members, err := manager.ListProjectMembers(ctx, proj.ID)
	if err != nil || len(members) != 0 {
		t.Fatalf("admin promotion did not clear project memberships: %#v, err=%v", members, err)
	}

	// Demoting admin -> user revokes active sessions.
	tok, err := sessions.Create(ctx, u.ID, now, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	demoted, _, err := manager.UpdateUser(ctx, UpdateUserInput{ID: u.ID, Role: meta.RoleUser})
	if err != nil || demoted.Role != meta.RoleUser {
		t.Fatalf("demote to user = (%#v, %v)", demoted, err)
	}
	if _, err := sessions.Authenticate(ctx, tok, now); !errors.Is(err, account.ErrSessionNotFound) {
		t.Fatalf("session survived admin->user demotion: err=%v", err)
	}
	_ = store
}

func TestProjectMemberManagementAndAuditFacts(t *testing.T) {
	ctx := context.Background()
	manager, _ := testManager(t)

	proj, _, err := manager.CreateProject(ctx, CreateProjectInput{Name: "Alpha", Slug: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	adminUser, _, err := manager.CreateUser(ctx, CreateUserInput{
		Username: "admin-user", Password: "password-123", Role: meta.RoleAdmin,
	})
	if err != nil {
		t.Fatal(err)
	}
	alice, _, err := manager.CreateUser(ctx, CreateUserInput{
		Username: "alice", Password: "password-123", Role: meta.RoleUser,
		DisplayName: "Alice", Email: "alice@example.com",
	})
	if err != nil {
		t.Fatal(err)
	}

	emptyMembers, err := manager.ListProjectMembers(ctx, proj.ID)
	if err != nil || emptyMembers == nil || len(emptyMembers) != 0 {
		t.Fatalf("ListProjectMembers(empty) = (%#v, %v)", emptyMembers, err)
	}
	if _, err := manager.ListProjectMembers(ctx, 999999); !IsErrorKind(err, ErrorNotFound) {
		t.Fatalf("ListProjectMembers(missing) err = %v, want ErrorNotFound", err)
	}

	// Add viewer.
	added, addFacts, err := manager.UpsertProjectMember(ctx, UpsertProjectMemberInput{
		ProjectID: proj.ID,
		UserID:    alice.ID,
		Role:      meta.ProjectRoleViewer,
	})
	if err != nil {
		t.Fatal(err)
	}
	if added.ProjectID != proj.ID || added.UserID != alice.ID || added.Username != "alice" ||
		added.Role != meta.ProjectRoleViewer {
		t.Fatalf("added view = %#v", added)
	}
	if addFacts.Action != "project_member.upsert" || addFacts.TargetType != "project_member" ||
		addFacts.TargetID != alice.ID || addFacts.TargetName != "alice" ||
		addFacts.TargetRole != meta.ProjectRoleViewer || addFacts.ProjectID != proj.ID ||
		addFacts.ProjectSlug != "alpha" || !reflect.DeepEqual(addFacts.ChangedFields, []string{"role"}) ||
		!addFacts.Success {
		t.Fatalf("unexpected upsert AuditFacts: %#v", addFacts)
	}

	// Upgrade to member.
	upgraded, upFacts, err := manager.UpsertProjectMember(ctx, UpsertProjectMemberInput{
		ProjectID: proj.ID,
		UserID:    alice.ID,
		Role:      meta.ProjectRoleMember,
	})
	if err != nil || upgraded.Role != meta.ProjectRoleMember || !upFacts.Success ||
		upFacts.TargetRole != meta.ProjectRoleMember {
		t.Fatalf("upgrade = (%#v, %#v, %v)", upgraded, upFacts, err)
	}

	// Validation and error kinds.
	for _, tc := range []struct {
		name     string
		input    UpsertProjectMemberInput
		wantKind ErrorKind
	}{
		{"zero project", UpsertProjectMemberInput{ProjectID: 0, UserID: alice.ID, Role: meta.ProjectRoleViewer}, ErrorInvalidInput},
		{"zero user", UpsertProjectMemberInput{ProjectID: proj.ID, UserID: 0, Role: meta.ProjectRoleViewer}, ErrorInvalidInput},
		{"invalid role", UpsertProjectMemberInput{ProjectID: proj.ID, UserID: alice.ID, Role: meta.RoleAdmin}, ErrorInvalidInput},
		{"missing project", UpsertProjectMemberInput{ProjectID: 999999, UserID: alice.ID, Role: meta.ProjectRoleViewer}, ErrorNotFound},
		{"missing user", UpsertProjectMemberInput{ProjectID: proj.ID, UserID: 999999, Role: meta.ProjectRoleViewer}, ErrorNotFound},
		{"global admin rejected", UpsertProjectMemberInput{ProjectID: proj.ID, UserID: adminUser.ID, Role: meta.ProjectRoleMember}, ErrorInvalidInput},
	} {
		_, facts, err := manager.UpsertProjectMember(ctx, tc.input)
		if !IsErrorKind(err, tc.wantKind) || facts.Success || facts.FailureReason == "" {
			t.Fatalf("%s: err=%v facts=%#v, want kind=%s and non-empty FailureReason", tc.name, err, facts, tc.wantKind)
		}
	}

	// Remove member and verify AuditFacts + missing member error.
	delFacts, err := manager.RemoveProjectMember(ctx, proj.ID, alice.ID)
	if err != nil {
		t.Fatal(err)
	}
	if delFacts.Action != "project_member.delete" || delFacts.TargetType != "project_member" ||
		delFacts.TargetID != alice.ID || delFacts.TargetName != "alice" ||
		delFacts.TargetRole != meta.ProjectRoleMember || delFacts.ProjectID != proj.ID ||
		delFacts.ProjectSlug != "alpha" || !delFacts.Success {
		t.Fatalf("unexpected delete AuditFacts: %#v", delFacts)
	}
	if facts, err := manager.RemoveProjectMember(ctx, proj.ID, alice.ID); !IsErrorKind(err, ErrorNotFound) ||
		facts.Success {
		t.Fatalf("repeat RemoveProjectMember = (%#v, %v), want ErrorNotFound", facts, err)
	}
	if facts, err := manager.RemoveProjectMember(ctx, 0, alice.ID); !IsErrorKind(err, ErrorInvalidInput) ||
		facts.Success {
		t.Fatalf("invalid RemoveProjectMember = (%#v, %v), want ErrorInvalidInput", facts, err)
	}
}

func TestSelfMonitoringProjectAllowsExplicitMembershipsWhileStayingProtected(t *testing.T) {
	ctx := context.Background()
	manager, store := testManager(t)

	self, _, err := store.BootstrapSelfMonitoring(ctx, "lo_test-self-monitoring-derived-token-value")
	if err != nil {
		t.Fatal(err)
	}
	alice, _, err := manager.CreateUser(ctx, CreateUserInput{
		Username: "triage-user", Password: "password-123", Role: meta.RoleUser,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Explicit grants on lazy-observe succeed with complete AuditFacts.
	view, addFacts, err := manager.UpsertProjectMember(ctx, UpsertProjectMemberInput{
		ProjectID: self.ID,
		UserID:    alice.ID,
		Role:      meta.ProjectRoleViewer,
	})
	if err != nil {
		t.Fatalf("UpsertProjectMember on lazy-observe failed: %v", err)
	}
	if view.Role != meta.ProjectRoleViewer || addFacts.Action != "project_member.upsert" ||
		addFacts.ProjectID != self.ID || addFacts.ProjectSlug != meta.SelfMonitoringProjectSlug ||
		addFacts.TargetID != alice.ID || addFacts.TargetName != "triage-user" ||
		addFacts.TargetRole != meta.ProjectRoleViewer || !addFacts.Success {
		t.Fatalf("unexpected lazy-observe upsert result=(%#v, %#v)", view, addFacts)
	}

	members, err := manager.ListProjectMembers(ctx, self.ID)
	if err != nil || len(members) != 1 || members[0].UserID != alice.ID {
		t.Fatalf("ListProjectMembers(lazy-observe) = (%#v, %v)", members, err)
	}

	delFacts, err := manager.RemoveProjectMember(ctx, self.ID, alice.ID)
	if err != nil {
		t.Fatalf("RemoveProjectMember on lazy-observe failed: %v", err)
	}
	if delFacts.Action != "project_member.delete" || delFacts.ProjectID != self.ID ||
		delFacts.ProjectSlug != meta.SelfMonitoringProjectSlug || delFacts.TargetID != alice.ID ||
		delFacts.TargetName != "triage-user" || delFacts.TargetRole != meta.ProjectRoleViewer || !delFacts.Success {
		t.Fatalf("unexpected lazy-observe delete facts=%#v", delFacts)
	}

	// Existing lazy-observe protections remain intact.
	if _, _, err := manager.UpdateProject(ctx, UpdateProjectInput{ID: self.ID, Name: "Renamed"}); !IsErrorKind(
		err,
		ErrorProtected,
	) {
		t.Fatalf("UpdateProject(lazy-observe) err=%v, want ErrorProtected", err)
	}
	if _, err := manager.DeleteProject(ctx, self.ID); !IsErrorKind(err, ErrorProtected) {
		t.Fatalf("DeleteProject(lazy-observe) err=%v, want ErrorProtected", err)
	}
	if _, _, err := manager.IssueProjectToken(ctx, IssueProjectTokenInput{
		ProjectID: self.ID, Name: "extra",
	}); !IsErrorKind(err, ErrorProtected) {
		t.Fatalf("IssueProjectToken(lazy-observe) err=%v, want ErrorProtected", err)
	}
	if _, err := manager.RevokeProjectToken(ctx, self.ID, 1); !IsErrorKind(err, ErrorProtected) {
		t.Fatalf("RevokeProjectToken(lazy-observe) err=%v, want ErrorProtected", err)
	}
}
