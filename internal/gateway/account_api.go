package gateway

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/eimsound/lazy-observe/internal/account"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/gofiber/fiber/v3"
)

const (
	csrfCookieName = "lo_csrf"
	csrfHeaderName = "X-CSRF-Token"
)

func (g *Gateway) buildSessionCookie(token string, expires time.Time) *fiber.Cookie {
	maxAge := int(sessionTTL.Seconds())
	if token == "" {
		maxAge = -1
	}
	return &fiber.Cookie{
		Name: "lo_session", Value: token, Path: "/", HTTPOnly: true,
		Secure: g.secureSessionCookie, SameSite: fiber.CookieSameSiteLaxMode,
		Expires: expires, MaxAge: maxAge,
	}
}

func (g *Gateway) buildCSRFCookie(value string, expires time.Time) *fiber.Cookie {
	maxAge := int(sessionTTL.Seconds())
	if value == "" {
		maxAge = -1
	}
	return &fiber.Cookie{
		Name: csrfCookieName, Value: value, Path: "/", HTTPOnly: false,
		Secure: g.secureSessionCookie, SameSite: fiber.CookieSameSiteLaxMode,
		Expires: expires, MaxAge: maxAge,
	}
}

func newCSRFToken() (string, error) {
	value := make([]byte, 32)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(value), nil
}

func (g *Gateway) changePassword(c fiber.Ctx) error {
	u, _ := c.Locals(userLocal).(meta.UserInfo)
	var body struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	_ = c.Bind().Body(&body)
	facts, err := g.account.ChangePassword(
		c.Context(), accountUser(u), body.CurrentPassword, body.NewPassword, c.Cookies("lo_session"),
	)
	g.auditAccountFacts(c, facts)
	if err != nil {
		if account.Stage(err) == "session_revoke_others" || shouldInvalidateOnAccountError(err) {
			g.notifyAuthInvalidation(c.Context())
		}
		return accountAPIError(c, err)
	}
	g.notifyAuthInvalidation(c.Context())
	g.removeInitialAdminPasswordFile(u.Username)
	return c.SendStatus(fiber.StatusNoContent)
}

// removeInitialAdminPasswordFile deletes the bootstrap-generated first-admin
// password file after the admin replaced that password: the plaintext is dead
// and should not stay readable on disk. The field is empty when
// security.admin_password_file names that same file (by path or identity), so a
// deployer-owned file is never removed. An already absent file is a normal
// repeat password change and stays silent; any other removal failure is logged
// without failing the change.
func (g *Gateway) removeInitialAdminPasswordFile(username string) {
	path := g.initialAdminPasswordFile
	if path == "" || username != meta.BootstrapAdminUsername {
		return
	}
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		g.logger.Warn(
			"could not remove initial admin password file",
			"path", path,
			"username", username,
			"err", err,
		)
	}
}

func (g *Gateway) updateMe(c fiber.Ctx) error {
	u, _ := c.Locals(userLocal).(meta.UserInfo)
	var body struct {
		DisplayName *string `json:"display_name"`
		Email       *string `json:"email"`
	}
	_ = c.Bind().Body(&body)
	updated, facts, err := g.account.UpdateProfile(c.Context(), accountUser(u), account.ProfileInput{
		DisplayName: body.DisplayName, Email: body.Email,
	})
	g.auditAccountFacts(c, facts)
	if err != nil {
		return accountAPIError(c, err)
	}
	// updateMe only modifies non-auth profile fields (display_name, email), and
	// GET /api/auth/me reads the authoritative user row from the database. Skip
	// auth-cache invalidation so a signed-in user cannot flush every replica's
	// caches by looping PUT /api/auth/me.
	return c.JSON(updated)
}

func (g *Gateway) listMySessions(c fiber.Ctx) error {
	u, _ := c.Locals(userLocal).(meta.UserInfo)
	token := c.Cookies("lo_session")
	sessions, err := g.account.ListSessions(c.Context(), u.ID, token)
	if err != nil {
		return accountAPIError(c, err)
	}
	return c.JSON(sessions)
}

func (g *Gateway) deleteMySession(c fiber.Ctx) error {
	u, _ := c.Locals(userLocal).(meta.UserInfo)
	id := c.Params("id")
	if strings.TrimSpace(id) == "" {
		return badRequest(c)
	}
	facts, err := g.account.RevokeSession(c.Context(), accountUser(u), id)
	g.auditAccountFacts(c, facts)
	if err != nil {
		if shouldInvalidateOnAccountError(err) {
			g.notifyAuthInvalidation(c.Context())
		}
		return accountAPIError(c, err)
	}
	g.notifyAuthInvalidation(c.Context())
	return c.SendStatus(fiber.StatusNoContent)
}

// shouldInvalidateOnAccountError reports whether an account-mutation error may
// have occurred after the database committed (for example a lost commit ACK),
// in which case caches must still be flushed and remote replicas notified.
func shouldInvalidateOnAccountError(err error) bool {
	if err == nil {
		return false
	}
	code := account.Code(err)
	return code == account.CodeUnavailable || code == ""
}

func accountAPIError(c fiber.Ctx, err error) error {
	switch account.Code(err) {
	case account.CodeInvalidRequest:
		return badRequest(c)
	case account.CodePasswordTooShort:
		return c.Status(fiber.StatusBadRequest).
			JSON(fiber.Map{"code": "password_too_short", "error": "new password must be at least 8 characters"})
	case account.CodeInvalidCurrentPassword:
		return c.Status(fiber.StatusUnauthorized).
			JSON(fiber.Map{"code": "invalid_current_password", "error": "current password is incorrect"})
	case account.CodeInvalidEmail:
		return c.Status(fiber.StatusBadRequest).
			JSON(fiber.Map{"code": "invalid_email", "error": "email address is invalid"})
	case account.CodeNotFound:
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "not found"})
	case account.CodeProjectNotFound:
		return c.Status(fiber.StatusNotFound).
			JSON(fiber.Map{"code": string(account.CodeProjectNotFound), "error": "project not found"})
	case account.CodeProjectForbidden:
		return c.Status(fiber.StatusForbidden).
			JSON(fiber.Map{"code": string(account.CodeProjectForbidden), "error": "project access forbidden"})
	case account.CodeConflict:
		return c.Status(fiber.StatusConflict).JSON(fiber.Map{"error": "conflict"})
	case account.CodeUnavailable:
		return c.Status(fiber.StatusServiceUnavailable).
			JSON(fiber.Map{"code": "service_unavailable", "error": "account service unavailable"})
	default:
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
	}
}

func (g *Gateway) listAudit(c fiber.Ctx) error {
	options := meta.AuditListOptions{
		Action:     strings.TrimSpace(c.Query("action")),
		Actor:      strings.TrimSpace(c.Query("actor")),
		TargetType: strings.TrimSpace(c.Query("target_type")),
		BeforeID:   intQuery(c, "before_id"),
		Limit:      intQuery(c, "limit"),
	}
	if projectID := c.Query("project_id"); projectID != "" {
		id, ok := parsePositiveInt(projectID)
		if !ok {
			return badRequest(c)
		}
		options.ProjectID = id
	}
	events, err := g.store.ListAudit(c.Context(), options)
	if err != nil {
		return apiError(c, err)
	}
	return c.JSON(events)
}

func intQuery(c fiber.Ctx, name string) int {
	value, err := strconv.Atoi(strings.TrimSpace(c.Query(name)))
	if err != nil || value < 0 {
		return 0
	}
	return value
}

func parsePositiveInt(value string) (int, bool) {
	id, err := strconv.Atoi(strings.TrimSpace(value))
	return id, err == nil && id > 0
}
