package handler

import (
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/opendatahub-io/ai-metering-service/internal/api"
	"github.com/opendatahub-io/ai-metering-service/internal/store"
)

const tenantHeader = "X-Tenant"

func RequireTenant() gin.HandlerFunc {
	return func(c *gin.Context) {
		tenant := c.GetHeader(tenantHeader)
		if tenant == "" {
			c.AbortWithStatusJSON(http.StatusForbidden, api.NewError(api.ErrMissingTenant, "missing X-Tenant header"))
			return
		}
		c.Set("tenant_id", tenant)
		c.Next()
	}
}

func getTenantID(c *gin.Context) string {
	return c.GetString("tenant_id")
}

// ForwardedIdentity injects the authenticated caller's identity, read from
// the configured headers, into the request context: "user" from the user
// header, "groups" from the groups header (a comma-separated list the
// proxy's auth layer extracted upstream), and "organization" from the
// organization header. All are trusted because the caller is authenticated
// upstream — the same rule the CloudEvent identity applies. The names are
// configurable because they are a contract with the proxy deployment
// (config userHeader / groupsHeader / organizationHeader; the standard
// X-MaaS-Username / X-MaaS-Group / X-MaaS-Organization-ID by default).
// Empty when the proxy forwarded no identity.
func ForwardedIdentity(userHeader, groupsHeader, organizationHeader string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if user := strings.TrimSpace(c.GetHeader(userHeader)); user != "" {
			c.Set("user", user)
		}
		if raw := c.GetHeader(groupsHeader); raw != "" {
			groups := make([]string, 0, 4)
			for _, g := range strings.Split(raw, ",") {
				if g = strings.TrimSpace(g); g != "" {
					groups = append(groups, g)
				}
			}
			if len(groups) > 0 {
				c.Set("groups", groups)
			}
		}
		if org := strings.TrimSpace(c.GetHeader(organizationHeader)); org != "" {
			c.Set("organization", org)
		}
		c.Next()
	}
}

// getActor returns the forwarded caller identity from the context — the
// same value the /my endpoints scope by. Empty when no proxy identity was present
// (recorded as an empty actor rather than guessing).
func getActor(c *gin.Context) string {
	return c.GetString("user")
}

// getGroups returns the forwarded caller's groups — the same groups
// /my/utilization matches group-subject policies against. Nil when the
// proxy forwarded none.
func getGroups(c *gin.Context) []string {
	if groups, ok := c.Get("groups"); ok {
		if list, ok := groups.([]string); ok {
			return list
		}
	}
	return nil
}

// getOrganization returns the forwarded caller's organization — the same
// organization /my/utilization matches organization-subject policies
// against. Empty when the proxy forwarded none.
func getOrganization(c *gin.Context) string {
	return c.GetString("organization")
}

func respondStoreError(c *gin.Context, err error, code, notFoundMessage, failureMessage string) {
	if errors.Is(err, store.ErrNotFound) {
		c.JSON(http.StatusNotFound, api.NewError(code, notFoundMessage))
		return
	}
	if serr, ok := err.(store.StoreError); ok && serr.Cause() != nil {
		log.Printf("%s: %v (cause: %v)", failureMessage, err, serr.Cause())
	} else {
		log.Printf("%s: %v", failureMessage, err)
	}
	c.JSON(http.StatusInternalServerError, api.NewError(code, failureMessage))
}
