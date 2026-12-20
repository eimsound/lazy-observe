package gateway

import (
	"net/http"
	"time"

	"github.com/eimsound/lazy-observe/internal/management"
	"github.com/gofiber/fiber/v3"
)

type projectMemberResponse struct {
	UserID      int       `json:"user_id"`
	Username    string    `json:"username"`
	DisplayName string    `json:"display_name,omitempty"`
	Email       string    `json:"email,omitempty"`
	Role        string    `json:"role"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func projectMemberJSON(member management.ProjectMemberView) projectMemberResponse {
	return projectMemberResponse{
		UserID:      member.UserID,
		Username:    member.Username,
		DisplayName: member.DisplayName,
		Email:       member.Email,
		Role:        member.Role,
		CreatedAt:   member.CreatedAt,
		UpdatedAt:   member.UpdatedAt,
	}
}

func (g *Gateway) listProjectMembers(c fiber.Ctx) error {
	if g.management == nil {
		return c.Status(http.StatusServiceUnavailable).
			JSON(fiber.Map{"code": "service_unavailable", "error": "management service unavailable"})
	}
	members, err := g.management.ListProjectMembers(c.Context(), currentProject(c).ID)
	if err != nil {
		return managementAPIError(c, err)
	}
	response := make([]projectMemberResponse, 0, len(members))
	for _, member := range members {
		response = append(response, projectMemberJSON(member))
	}
	return c.JSON(fiber.Map{"members": response})
}

func (g *Gateway) upsertProjectMember(c fiber.Ctx) error {
	proj := currentProject(c)
	userID, ok := parsePositiveInt(c.Params("userID"))
	if !ok {
		g.auditManagement(c, auditEvent{
			Action:        "project_member.upsert",
			TargetType:    "project_member",
			ProjectID:     proj.ID,
			ProjectSlug:   proj.Slug,
			Success:       false,
			FailureReason: "invalid_target_id",
		})
		return badRequest(c)
	}
	var body struct {
		Role string `json:"role"`
	}
	if decodeStrictJSON(requestBody(c), &body) != nil {
		g.auditManagement(c, auditEvent{
			Action:        "project_member.upsert",
			TargetType:    "project_member",
			TargetID:      userID,
			ProjectID:     proj.ID,
			ProjectSlug:   proj.Slug,
			Success:       false,
			FailureReason: "invalid_request",
		})
		return badRequest(c)
	}
	if g.management == nil {
		return c.Status(http.StatusServiceUnavailable).
			JSON(fiber.Map{"code": "service_unavailable", "error": "management service unavailable"})
	}
	member, facts, err := g.management.UpsertProjectMember(c.Context(), management.UpsertProjectMemberInput{
		ProjectID: proj.ID,
		UserID:    userID,
		Role:      body.Role,
	})
	g.auditManagementFacts(c, facts)
	if err != nil {
		if shouldInvalidateOnManagementError(err) {
			g.notifyAuthInvalidation(c.Context())
		}
		return managementAPIError(c, err)
	}
	g.notifyAuthInvalidation(c.Context())
	return c.JSON(projectMemberJSON(member))
}

func (g *Gateway) removeProjectMember(c fiber.Ctx) error {
	proj := currentProject(c)
	userID, ok := parsePositiveInt(c.Params("userID"))
	if !ok {
		g.auditManagement(c, auditEvent{
			Action:        "project_member.delete",
			TargetType:    "project_member",
			ProjectID:     proj.ID,
			ProjectSlug:   proj.Slug,
			Success:       false,
			FailureReason: "invalid_target_id",
		})
		return badRequest(c)
	}
	if g.management == nil {
		return c.Status(http.StatusServiceUnavailable).
			JSON(fiber.Map{"code": "service_unavailable", "error": "management service unavailable"})
	}
	facts, err := g.management.RemoveProjectMember(c.Context(), proj.ID, userID)
	g.auditManagementFacts(c, facts)
	if err != nil {
		if shouldInvalidateOnManagementError(err) {
			g.notifyAuthInvalidation(c.Context())
		}
		return managementAPIError(c, err)
	}
	g.notifyAuthInvalidation(c.Context())
	return c.SendStatus(fiber.StatusNoContent)
}
