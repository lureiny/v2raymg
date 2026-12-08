package http

import (
	"encoding/base64"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
)

// InboundAccessChecker is an optional extension of UserLister (implemented by
// *usermanager.UserManager) for evaluating inbound access control against an
// inbound's allowed user groups.
type InboundAccessChecker interface {
	CanUserAccessInboundByUsername(username string, inboundGroups []string) bool
}

// UserLister provides user lookup for HTTP handlers.
type UserLister interface {
	// ListUsersWithPasswd returns a map of username -> password for all active users.
	// Used by Hysteria2 authentication and port rotation.
	ListUsersWithPasswd() map[string]string
	// GetUser returns the full UserSpec for the given username.
	// Used by login and profile handlers.
	GetUser(username string) (*contracts.User, error)
}

type AuthHysteria2Data struct {
	Addr string `json:"addr"`
	Auth string `json:"auth"`
	TX   int64  `json:"tx"`
}

type AuthHysteria2 struct{ HttpHandlerImp }

func (handler *AuthHysteria2) parseParam(c *gin.Context) map[string]string {
	parasMap := map[string]string{}
	var req AuthHysteria2Data
	if err := c.ShouldBindJSON(&req); err != nil {
		log.Debug("parse hysteria2 auth req failed", "err", err)
		return parasMap
	}
	parasMap["addr"] = req.Addr
	parasMap["auth"] = req.Auth
	parasMap["tx"] = strconv.FormatInt(req.TX, 10)
	return parasMap
}

func (handler *AuthHysteria2) handlerFunc(c *gin.Context) {
	parasMap := handler.parseParam(c)
	srv := handler.getHttpServer()
	ul := srv.userLister
	if parasMap["auth"] == "" || (ul == nil && srv.chainRelayAuth == nil) {
		c.JSON(403, gin.H{"ok": false})
		return
	}
	var (
		hasGate          bool
		humanGateBlocked bool
		inboundGroups    []string
		checker          InboundAccessChecker
	)
	if cm := srv.getContainerMgr(); cm != nil {
		hyContainer, ok := cm.Get(contracts.ContainerHysteria)
		if !ok || hyContainer == nil {
			// hysteria container is dynamically disabled / unloaded -> Fail-Closed.
			c.JSON(403, gin.H{"ok": false})
			return
		}
		if mp, ok := hyContainer.(container.InboundMetaProvider); ok {
			meta, found := mp.GetInboundMeta("hysteria-default")
			if !found {
				if inbs := hyContainer.ListInboundConfigs(); len(inbs) > 0 {
					meta, found = mp.GetInboundMeta(inbs[0].Tag())
				}
			}
			if !found {
				// hysteria-default is disabled (no active inbound metadata) -> Fail-Closed.
				c.JSON(403, gin.H{"ok": false})
				return
			}
			if ul != nil {
				if ac, ok := ul.(InboundAccessChecker); ok {
					hasGate = true
					checker = ac
					inboundGroups = meta.Groups
				} else if len(meta.Groups) > 0 {
					// Restricted inbound cannot be verified without InboundAccessChecker -> Fail-Closed for human users,
					// while still allowing chain relay auth token validation below.
					humanGateBlocked = true
				}
			}
		} else {
			// hysteria container does not expose InboundMetaProvider -> Fail-Closed.
			c.JSON(403, gin.H{"ok": false})
			return
		}
	} else if ul != nil {
		if ac, ok := ul.(InboundAccessChecker); ok {
			hasGate = true
			checker = ac
			inboundGroups = nil
		}
	}
	if ul != nil && !humanGateBlocked {
		for name, passwd := range ul.ListUsersWithPasswd() {
			if passwd == parasMap["auth"] ||
				base64.RawStdEncoding.EncodeToString([]byte(passwd)) == parasMap["auth"] {
				if hasGate && !checker.CanUserAccessInboundByUsername(name, inboundGroups) {
					continue
				}
				c.JSON(200, map[string]interface{}{
					"ok": true,
					"id": name,
				})
				return
			}
		}
	}
	if srv.chainRelayAuth != nil {
		if relayID, ok := srv.chainRelayAuth.ValidateAuthToken(contracts.ContainerHysteria, "hysteria-default", parasMap["auth"]); ok {
			c.JSON(200, map[string]interface{}{
				"ok": true,
				"id": "__relay:" + relayID,
			})
			return
		}
	}
	c.JSON(403, gin.H{"ok": false})
}

func (handler *AuthHysteria2) getHandlers() []gin.HandlerFunc {
	return []gin.HandlerFunc{handler.handlerFunc}
}

func (handler *AuthHysteria2) getRelativePath() string { return "/api/authHysteria2" }

func (handler *AuthHysteria2) help() string {
	return `/api/authHysteria2 auth hysteria2服务`
}
