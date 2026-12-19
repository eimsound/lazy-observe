package management

import (
	"context"
	"strings"
	"testing"
)

func TestSourceMapUploadTokenLifecycleValidationAndProjectIsolation(t *testing.T) {
	manager, store := testManager(t)
	ctx := context.Background()

	alpha, _, err := manager.CreateProject(ctx, CreateProjectInput{Name: "Alpha", Slug: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	beta, _, err := manager.CreateProject(ctx, CreateProjectInput{Name: "Beta", Slug: "beta"})
	if err != nil {
		t.Fatal(err)
	}

	// Input & existence validation on IssueSourceMapUploadToken.
	if _, facts, err := manager.IssueSourceMapUploadToken(ctx, IssueSourceMapUploadTokenInput{
		ProjectID: 99999,
		Name:      "ci",
	}); !IsErrorKind(err, ErrorNotFound) || facts.Success || facts.FailureReason != "not_found" {
		t.Fatalf("unknown project issue: err=%v facts=%#v", err, facts)
	}
	if _, facts, err := manager.IssueSourceMapUploadToken(ctx, IssueSourceMapUploadTokenInput{
		ProjectID: alpha.ID,
		Name:      "   ",
	}); !IsErrorKind(err, ErrorInvalidInput) || facts.Success {
		t.Fatalf("blank name issue: err=%v facts=%#v", err, facts)
	}
	if _, facts, err := manager.IssueSourceMapUploadToken(ctx, IssueSourceMapUploadTokenInput{
		ProjectID: alpha.ID,
		Name:      "ci",
		Invalid:   true,
	}); !IsErrorKind(err, ErrorInvalidInput) || facts.Success {
		t.Fatalf("invalid flag issue: err=%v facts=%#v", err, facts)
	}

	// Issue a valid los_ token for Alpha.
	issued, createFacts, err := manager.IssueSourceMapUploadToken(ctx, IssueSourceMapUploadTokenInput{
		ProjectID: alpha.ID,
		Name:      "  github-actions-release  ",
	})
	if err != nil {
		t.Fatalf("IssueSourceMapUploadToken: %v", err)
	}
	if !strings.HasPrefix(issued.Value, "los_") {
		t.Fatalf("issued token value %q does not have los_ prefix", issued.Value)
	}
	if issued.Token.Name != "github-actions-release" || issued.Token.Revoked {
		t.Fatalf("unexpected token view: %#v", issued.Token)
	}
	if !createFacts.Success ||
		createFacts.Action != auditSourceMapUploadTokenCreate ||
		createFacts.TargetType != auditSourceMapUploadTokenTarget ||
		createFacts.ProjectID != alpha.ID ||
		createFacts.ProjectSlug != "alpha" ||
		createFacts.TargetID != issued.Token.ID {
		t.Fatalf("unexpected create audit facts: %#v", createFacts)
	}

	// Authenticate the raw los_ token against the backing store.
	authedProj, err := store.AuthenticateSourceMapUploadToken(ctx, issued.Value)
	if err != nil || authedProj.ID != alpha.ID {
		t.Fatalf("AuthenticateSourceMapUploadToken proj=%#v err=%v", authedProj, err)
	}

	// List tokens for Alpha (non-secret views only) and verify unknown project returns ErrorNotFound.
	listed, err := manager.ListSourceMapUploadTokens(ctx, alpha.ID)
	if err != nil || len(listed) != 1 || listed[0].ID != issued.Token.ID {
		t.Fatalf("ListSourceMapUploadTokens listed=%#v err=%v", listed, err)
	}
	if _, err := manager.ListSourceMapUploadTokens(ctx, 99999); !IsErrorKind(err, ErrorNotFound) {
		t.Fatalf("ListSourceMapUploadTokens unknown project err=%v, want ErrorNotFound", err)
	}

	// Revoke validation: invalid tokenID <= 0 and cross-project revocation must fail closed.
	if facts, err := manager.RevokeSourceMapUploadToken(ctx, alpha.ID, 0); !IsErrorKind(
		err,
		ErrorInvalidInput,
	) || facts.FailureReason != "invalid_target_id" {
		t.Fatalf("zero tokenID revoke: err=%v facts=%#v", err, facts)
	}
	if facts, err := manager.RevokeSourceMapUploadToken(ctx, beta.ID, issued.Token.ID); !IsErrorKind(
		err,
		ErrorNotFound,
	) || facts.Success {
		t.Fatalf("cross-project revoke must fail with ErrorNotFound: err=%v facts=%#v", err, facts)
	}
	if _, err := store.AuthenticateSourceMapUploadToken(ctx, issued.Value); err != nil {
		t.Fatalf("cross-project revoke attempt must not affect alpha token: %v", err)
	}

	// Valid revocation on Alpha succeeds and invalidates authentication.
	revokeFacts, err := manager.RevokeSourceMapUploadToken(ctx, alpha.ID, issued.Token.ID)
	if err != nil {
		t.Fatalf("RevokeSourceMapUploadToken: %v", err)
	}
	if !revokeFacts.Success ||
		revokeFacts.Action != auditSourceMapUploadTokenRevoke ||
		revokeFacts.ProjectSlug != "alpha" ||
		revokeFacts.TargetID != issued.Token.ID {
		t.Fatalf("unexpected revoke audit facts: %#v", revokeFacts)
	}
	if _, err := store.AuthenticateSourceMapUploadToken(ctx, issued.Value); err == nil {
		t.Fatal("revoked los_ token unexpectedly authenticated")
	}
}
