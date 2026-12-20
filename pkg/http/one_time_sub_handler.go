package http

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/store"
)

const (
	// OneTimeSubTokenPrefix identifies node-local single-use subscription tokens
	// passed to GET /sub?token=ott_... so normal auth tokens never hit SQLite.
	OneTimeSubTokenPrefix = "ott_"

	defaultOneTimeSubTokenTTL        int64 = 86400 // 24h
	maxActiveOneTimeSubTokensPerUser       = 20
	oneTimeSubTokenRandomBytes             = 32
	oneTimeSubTokenDisplayPrefixLen        = 12
	maxOneTimeSubBodyBytes           int64 = 1 << 20
)

type oneTimeSubCreateRequest struct {
	TTL *int64 `json:"ttl"`
}

type oneTimeSubTokenItem struct {
	ID          string `json:"id"`
	TokenPrefix string `json:"token_prefix"`
	CreatedAt   int64  `json:"created_at"`
	ExpiresAt   int64  `json:"expires_at"`
}

func hashOneTimeSubToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func generateOneTimeSubToken() (string, error) {
	var buf [oneTimeSubTokenRandomBytes]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return OneTimeSubTokenPrefix + base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

func requireOneTimeSubContext(c *gin.Context, s *HttpServer) (string, store.OneTimeSubTokenStore, bool) {
	username := callerFromGin(c).Username
	if username == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"code": http.StatusUnauthorized, "msg": "JWT required"})
		return "", nil, false
	}
	if s == nil || s.oneTimeSubTokenStore == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"code": http.StatusInternalServerError, "msg": "one-time subscription store not configured"})
		return "", nil, false
	}
	return username, s.oneTimeSubTokenStore, true
}

func parseOneTimeSubTTL(c *gin.Context, now int64) (expiresAt int64, status int, msg string) {
	ttl := defaultOneTimeSubTokenTTL
	if c.Request != nil && c.Request.Body != nil && c.Request.Body != http.NoBody {
		raw, err := io.ReadAll(io.LimitReader(c.Request.Body, maxOneTimeSubBodyBytes+1))
		if err != nil {
			return 0, http.StatusBadRequest, "invalid request body: " + err.Error()
		}
		if int64(len(raw)) > maxOneTimeSubBodyBytes {
			return 0, http.StatusBadRequest, "request body too large"
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) > 0 {
			var req oneTimeSubCreateRequest
			dec := json.NewDecoder(bytes.NewReader(trimmed))
			if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
				return 0, http.StatusBadRequest, "invalid request body: " + err.Error()
			}
			// Reject trailing non-whitespace tokens after the first JSON value.
			var extra any
			if err := dec.Decode(&extra); err != nil && !errors.Is(err, io.EOF) {
				return 0, http.StatusBadRequest, "invalid request body: " + err.Error()
			} else if err == nil {
				return 0, http.StatusBadRequest, "invalid request body: unexpected trailing data"
			}
			if req.TTL != nil {
				ttl = *req.TTL
			}
		}
	}

	if ttl < 0 {
		return 0, http.StatusBadRequest, "ttl must be >= 0"
	}
	if ttl == 0 {
		return 0, 0, ""
	}
	if ttl > math.MaxInt64-now {
		return 0, http.StatusBadRequest, "ttl overflows timestamp"
	}
	return now + ttl, 0, ""
}

// OneTimeSubCreateHandler handles POST /api/sub/once.
// Always JWT-only, self-only, and strictly local to the current node.
type OneTimeSubCreateHandler struct{ HttpHandlerImp }

func (handler *OneTimeSubCreateHandler) handlerFunc(c *gin.Context) {
	s := handler.getHttpServer()
	username, st, ok := requireOneTimeSubContext(c, s)
	if !ok {
		return
	}

	if s.userLister != nil {
		user, err := s.userLister.GetUser(username)
		if err != nil || user == nil {
			c.JSON(http.StatusNotFound, gin.H{"code": http.StatusNotFound, "msg": "user not found"})
			return
		}
		if user.IsDeleting() {
			c.JSON(http.StatusForbidden, gin.H{"code": http.StatusForbidden, "msg": "user is deleting"})
			return
		}
		if user.IsExpired() {
			c.JSON(http.StatusForbidden, gin.H{"code": http.StatusForbidden, "msg": "user has expired"})
			return
		}
	}

	now := time.Now().Unix()
	expiresAt, errStatus, errMsg := parseOneTimeSubTTL(c, now)
	if errStatus != 0 {
		c.JSON(errStatus, gin.H{"code": errStatus, "msg": errMsg})
		return
	}

	rawToken, err := generateOneTimeSubToken()
	if err != nil {
		log.Error("sub/once: generate token failed", "user", username, "err", err)
		c.JSON(http.StatusInternalServerError, gin.H{"code": http.StatusInternalServerError, "msg": "failed to generate one-time subscription token"})
		return
	}

	prefix := rawToken
	if len(prefix) > oneTimeSubTokenDisplayPrefixLen {
		prefix = prefix[:oneTimeSubTokenDisplayPrefixLen]
	}
	rec := &store.OneTimeSubTokenRecord{
		ID:          uuid.NewString(),
		Username:    username,
		TokenHash:   hashOneTimeSubToken(rawToken),
		TokenPrefix: prefix,
		CreatedAt:   now,
		ExpiresAt:   expiresAt,
	}

	if err := st.Create(rec, maxActiveOneTimeSubTokensPerUser, now); err != nil {
		if errors.Is(err, store.ErrOneTimeSubTokenLimitReached) {
			c.JSON(http.StatusBadRequest, gin.H{"code": http.StatusBadRequest, "msg": "active one-time subscription token limit reached (max 20)"})
			return
		}
		log.Error("sub/once: create token failed", "user", username, "id", rec.ID, "err", err)
		c.JSON(http.StatusInternalServerError, gin.H{"code": http.StatusInternalServerError, "msg": "failed to create one-time subscription token"})
		return
	}

	log.Info("sub/once: created token", "user", username, "id", rec.ID, "token_prefix", rec.TokenPrefix, "expires_at", rec.ExpiresAt)
	c.JSON(http.StatusOK, gin.H{
		"code":       0,
		"msg":        "ok",
		"id":         rec.ID,
		"token":      rawToken,
		"sub_path":   "/sub?token=" + rawToken,
		"expires_at": rec.ExpiresAt,
	})
}

func (handler *OneTimeSubCreateHandler) getHandlers() []gin.HandlerFunc {
	return []gin.HandlerFunc{handler.handlerFunc}
}

func (handler *OneTimeSubCreateHandler) getRelativePath() string { return "/sub/once" }

func (handler *OneTimeSubCreateHandler) help() string {
	return `/api/sub/once
	POST /api/sub/once
	Header: Authorization: Bearer <jwt> (JWT required; X-Token rejected; self-only; local node only)
	Optional JSON body: {"ttl": 86400} (seconds; omitted/null defaults to 86400; 0 never expires; <0 rejected)
	Creates a single-use subscription token (max 20 active per user) burned immediately on GET /sub auth.`
}

// OneTimeSubListHandler handles GET /api/sub/once.
// Always JWT-only, self-only, and strictly local to the current node.
type OneTimeSubListHandler struct{ HttpHandlerImp }

func (handler *OneTimeSubListHandler) handlerFunc(c *gin.Context) {
	username, st, ok := requireOneTimeSubContext(c, handler.getHttpServer())
	if !ok {
		return
	}

	records, err := st.ListActiveByUser(username, time.Now().Unix())
	if err != nil {
		log.Error("sub/once: list tokens failed", "user", username, "err", err)
		c.JSON(http.StatusInternalServerError, gin.H{"code": http.StatusInternalServerError, "msg": "failed to list one-time subscription tokens"})
		return
	}

	tokens := make([]oneTimeSubTokenItem, 0, len(records))
	for _, rec := range records {
		if rec == nil {
			continue
		}
		tokens = append(tokens, oneTimeSubTokenItem{
			ID:          rec.ID,
			TokenPrefix: rec.TokenPrefix,
			CreatedAt:   rec.CreatedAt,
			ExpiresAt:   rec.ExpiresAt,
		})
	}
	c.JSON(http.StatusOK, gin.H{
		"code":   0,
		"msg":    "ok",
		"tokens": tokens,
	})
}

func (handler *OneTimeSubListHandler) getHandlers() []gin.HandlerFunc {
	return []gin.HandlerFunc{handler.handlerFunc}
}

func (handler *OneTimeSubListHandler) getRelativePath() string { return "/sub/once" }

func (handler *OneTimeSubListHandler) help() string {
	return `/api/sub/once
	GET /api/sub/once
	Header: Authorization: Bearer <jwt> (JWT required; X-Token rejected; self-only; local node only)
	Lists the caller's active unconsumed one-time subscription token metadata (no plaintext token or hash).`
}

// OneTimeSubDeleteHandler handles DELETE /api/sub/once/:id.
// Always JWT-only, self-only, and strictly local to the current node.
type OneTimeSubDeleteHandler struct{ HttpHandlerImp }

func (handler *OneTimeSubDeleteHandler) handlerFunc(c *gin.Context) {
	username, st, ok := requireOneTimeSubContext(c, handler.getHttpServer())
	if !ok {
		return
	}

	id := strings.TrimSpace(c.Param("id"))
	if id == "" {
		c.JSON(http.StatusBadRequest, gin.H{"code": http.StatusBadRequest, "msg": "token id is required"})
		return
	}

	if err := st.DeleteByID(id, username); err != nil {
		if errors.Is(err, store.ErrOneTimeSubTokenNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"code": http.StatusNotFound, "msg": "one-time subscription token not found"})
			return
		}
		log.Error("sub/once: delete token failed", "user", username, "id", id, "err", err)
		c.JSON(http.StatusInternalServerError, gin.H{"code": http.StatusInternalServerError, "msg": "failed to delete one-time subscription token"})
		return
	}

	log.Info("sub/once: deleted token", "user", username, "id", id)
	c.JSON(http.StatusOK, gin.H{"code": 0, "msg": "ok"})
}

func (handler *OneTimeSubDeleteHandler) getHandlers() []gin.HandlerFunc {
	return []gin.HandlerFunc{handler.handlerFunc}
}

func (handler *OneTimeSubDeleteHandler) getRelativePath() string { return "/sub/once/:id" }

func (handler *OneTimeSubDeleteHandler) help() string {
	return `/api/sub/once/:id
	DELETE /api/sub/once/:id
	Header: Authorization: Bearer <jwt> (JWT required; X-Token rejected; self-only; local node only)
	Revokes the caller's own unconsumed one-time subscription token on this node.`
}
