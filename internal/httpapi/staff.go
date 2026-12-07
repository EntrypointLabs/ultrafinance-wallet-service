// Staff roles for admin routes. The staff token only says who is calling: its sub is matched to the stored
// platform_user row's sign-in subject (a Stytch member id, or the row id for the local dev issuer), never to an email.
// What they may do comes from that row, read fresh on every request, so disabling a person or changing their role
// takes effect at once.
// RequireStaff refuses anyone who is not an active staff member with one of the listed roles and saves the row on
// the request for handlers to read back with StaffFrom.

package httpapi

import (
	"context"
	"slices"

	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/gin-gonic/gin"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
)

// These are the stored staff roles that admin routes check.
const (
	StaffAdmin    = "admin"
	StaffEngineer = "engineer"
	StaffRisk     = "risk"
)

// staffKey is the gin context key the signed-in staff member is saved under.
const staffKey = "httpapi.staff"

// LoadStaff reads the signed-in staff member's stored row and refuses them unless it is active and, when roles are given, has one of them.
func LoadStaff(c *gin.Context, db bun.IDB, roles ...string) (model.PlatformUser, error) {
	claims, ok := auth.ClaimsFrom(c)
	if !ok {
		return model.PlatformUser{}, httperror.Unauthorized("unauthorized")
	}
	user, err := activeStaff(c.Request.Context(), db, claims.Subject)
	if err != nil {
		return model.PlatformUser{}, httperror.Forbidden("not an active staff member")
	}
	if len(roles) > 0 && !slices.Contains(roles, user.Role) {
		return model.PlatformUser{}, httperror.Forbidden("your staff role cannot do this")
	}
	return user, nil
}

// RequireStaff lets a request through only for an active staff member with one of the roles, and saves their row on the request.
func RequireStaff(d Deps, roles ...string) gin.HandlerFunc {
	return func(c *gin.Context) {
		user, err := LoadStaff(c, d.DB.DB, roles...)
		if err != nil {
			d.Fail(c, err)
			c.Abort()
			return
		}
		c.Set(staffKey, user)
		c.Next()
	}
}

// StaffFrom returns the staff member RequireStaff saved on the request.
func StaffFrom(c *gin.Context) (model.PlatformUser, bool) {
	v, ok := c.Get(staffKey)
	if !ok {
		return model.PlatformUser{}, false
	}
	user, ok := v.(model.PlatformUser)
	return user, ok
}

// activeStaff loads the active staff member whose sign-in subject is the given token sub.
func activeStaff(ctx context.Context, db bun.IDB, subject string) (model.PlatformUser, error) {
	var u model.PlatformUser
	err := db.NewSelect().Model(&u).Where("subject = ?", subject).Where("status = 'active'").Scan(ctx)
	return u, store.Wrap(err)
}
