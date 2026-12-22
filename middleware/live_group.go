package middleware

import (
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
)

// bindUserGroup records the group of the authenticated user, which decides the
// channels a request may use. A failed lookup leaves the group empty, so no channel
// matches. Parameters: c is the request context that passed TokenAuth. Returns: the
// group.
func bindUserGroup(c *gin.Context) string {
	userGroup := ""
	if user, ok := c.Value(ctxkey.UserObj).(*model.User); ok && user != nil {
		userGroup = user.Group
	}
	if userGroup == "" {
		var err error
		if userGroup, err = model.CacheGetUserGroup(gmw.Ctx(c), c.GetInt(ctxkey.Id)); err != nil {
			gmw.GetLogger(c).Warn("failed to load user group, continuing with available group",
				zap.Int("user_id", c.GetInt(ctxkey.Id)), zap.String("error", errMessage(err)))
		}
	}
	c.Set(ctxkey.Group, userGroup)
	return userGroup
}

// BindUserGroup returns the middleware for authenticated routes that skip Distribute
// but whose handlers select or check a channel themselves, such as the operations on an
// existing GPT-Live session. Distribute binds the group on every other relay route. It
// takes no parameters and returns the gin handler.
func BindUserGroup() gin.HandlerFunc {
	return func(c *gin.Context) {
		bindUserGroup(c)
		c.Next()
	}
}
