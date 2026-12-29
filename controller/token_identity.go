package controller

import (
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"net/http"
)

// GetTokenIdentity returns only the authoritative public owner and key IDs.
// This is a zero-cost authentication assertion; it performs no quota debit.
func GetTokenIdentity(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	owner := c.GetString(ctxkey.UserUUID)
	key := c.GetString(ctxkey.TokenUUID)
	ownerUUID, ownerErr := uuid.Parse(owner)
	keyUUID, keyErr := uuid.Parse(key)
	if ownerErr != nil || keyErr != nil || ownerUUID == uuid.Nil || keyUUID == uuid.Nil ||
		ownerUUID.String() != owner || keyUUID.String() != key {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "identity unavailable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": gin.H{"user_uuid": owner, "token_uuid": key}})
}
